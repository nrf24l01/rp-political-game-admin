// The web provider glue. It adapts Game internals to the web.Provider
// interface: read-only overview queries, host corrections, players and tags,
// the isolated sandbox battle and the Telegram Desktop import pipeline.
package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/countries"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/knowledge"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
	"slices"
)

// Compile-time interface check.
var _ web.Provider = (*Game)(nil)

// webCountry mirrors web-friendly country fields.
type webCountry struct {
	Code       string `json:"code"`
	Title      string `json:"title"`
	PlayerID   int64  `json:"player_id"`
	NPCOrder   *int16 `json:"npc_order"`
	Active     bool   `json:"active"`
	NPCEnabled bool   `json:"npc_enabled"`
}

func toWebCountries(rows []postgres.CountryRow) []webCountry {
	out := make([]webCountry, 0, len(rows))
	for _, r := range rows {
		out = append(out, webCountry{r.Code, r.Title, r.PlayerID, r.NPCOrder, r.Active, r.NPCEnabled})
	}
	return out
}

func toWebEvents(rows []postgres.WebEventRow) []web.EventRow {
	out := make([]web.EventRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, web.EventRow{
			MsgID: r.MsgID, Rev: r.Rev, Day: r.Day, PostedAt: r.PostedAt,
			Country: r.Country, Origin: r.Origin, Body: r.Body, AuthorID: r.AuthorID,
			SenderTag: r.SenderTag, Affected: r.Affected, ExtractFailed: r.ExtractFailed,
			Version: r.Version, Processing: r.Processing, ExtractError: extractErrorHint(r.ExtractError),
			Effects: decodeEffects(r.Effects), Unresolved: decodeUnresolved(r.Unresolved),
		})
	}
	return out
}

// decodeEffects unpacks the stored effect_set JSON; a malformed row degrades
// to an empty list, never to a panel error.
func decodeEffects(raw []byte) []web.Effect {
	var out []web.Effect
	if len(raw) > 0 && json.Unmarshal(raw, &out) != nil {
		return []web.Effect{}
	}
	if out == nil {
		return []web.Effect{}
	}
	return out
}

// decodeUnresolved unpacks the stored unresolved quotes the same way.
func decodeUnresolved(raw []byte) []string {
	var out []string
	if len(raw) > 0 && json.Unmarshal(raw, &out) != nil {
		return []string{}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// extractErrorHint turns the stored provider error code into a short Russian
// hint: what happened and what the host should do next. The raw code never
// reaches the panel.
func extractErrorHint(code string) string {
	switch code {
	case "":
		return ""
	case "invalid":
		return "разбор не принят: проверьте текст события и нажмите «Обработать заново»"
	case "provider":
		return "модель недоступна: повторите обработку позже"
	case "stale":
		return "разбор устарел: нажмите «Обработать заново»"
	default:
		return "разбор не удался: нажмите «Обработать заново»"
	}
}

func (g *Game) Overview(ctx context.Context) (any, error) {
	var out struct {
		Day       string         `json:"day"`
		Countries []webCountry   `json:"countries"`
		Counts    map[string]int `json:"counts"`
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		day, err := g.repo.GameDay(ctx, tx)
		if err != nil {
			return err
		}
		out.Day = day
		cs, err := g.repo.CountriesFull(ctx, tx)
		if err != nil {
			return err
		}
		out.Countries = toWebCountries(cs)
		events, err := g.repo.WebEvents(ctx, tx, nil, "", time.Time{}, time.Time{}, 0, 200)
		if err != nil {
			return err
		}
		out.Counts = map[string]int{"events": len(events)}
		return nil
	})
	return &out, err
}

func (g *Game) Events(ctx context.Context, f web.EventFilter) (any, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	parse := func(s string) (time.Time, error) {
		if s == "" {
			return time.Time{}, nil
		}
		return time.Parse("2006-01-02", s)
	}
	from, err := parse(f.From)
	if err != nil {
		return nil, errUser("неверная дата from")
	}
	to, err := parse(f.To)
	if err != nil {
		return nil, errUser("неверная дата to")
	}
	codes := make([]string, 0, len(f.Countries)+1)
	for _, c := range f.Countries {
		if c = normalizeCountry(c); c != "" && !slices.Contains(codes, c) {
			codes = append(codes, c)
		}
	}
	if c := normalizeCountry(f.Country); c != "" && !slices.Contains(codes, c) {
		codes = append(codes, c)
	}
	var events []web.EventRow
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := g.repo.WebEvents(ctx, tx, codes, f.Query, from, to, f.MsgID, limit)
		if err != nil {
			return err
		}
		events = toWebEvents(rows)
		if events == nil {
			events = []web.EventRow{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"events": events}, nil
}

// AddEvent stores a manual host correction as an admin post with its source.
// It follows the same pipeline as a group post: stored revision, then the
// existing extraction chain.
func (g *Game) AddEvent(ctx context.Context, req web.AddEventRequest) (any, error) {
	if strings.TrimSpace(req.Text) == "" {
		return nil, errUser("текст события пуст")
	}
	body := req.Text
	if req.Source != "" {
		body += "\n\nИсточник: " + req.Source
	}
	host := g.webHost(ctx)
	// An explicit day makes the event dated: it owns its calendar day, so a
	// late manual entry lands where the host placed it, replaying the
	// chronicle from cached parses. An empty day keeps the compatibility
	// path: the event is queued at the current game day.
	day := strings.TrimSpace(req.Day)
	dated := false
	if day != "" {
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return nil, errUser("неверная дата: нужен формат ГГГГ-ММ-ДД")
		}
		dated = true
	}
	// A host event may affect several countries at once; the single-country
	// form merges in for compatibility.
	codes := make([]string, 0, len(req.Countries)+1)
	for _, c := range req.Countries {
		if c = normalizeCountry(c); c != "" && !slices.Contains(codes, c) {
			codes = append(codes, c)
		}
	}
	if c := normalizeCountry(req.Country); c != "" && !slices.Contains(codes, c) {
		codes = append(codes, c)
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		// Synthetic IDs decrease below zero and never collide with Telegram.
		id, err := g.repo.NextWebEventID(ctx, tx)
		if err != nil {
			return err
		}
		if err := g.appendPost(ctx, tx, Post{
			ID: id, User: host, Body: body, Origin: "admin", Sent: g.Now(),
			Day: day, Dated: dated, Silent: true,
		}); err != nil {
			return err
		}
		// Each affected country gets its own binding; no code gluing.
		binding := map[string]string{}
		for _, c := range codes {
			binding[c] = "host"
		}
		rev, err := g.repo.LatestRevision(ctx, tx, id)
		if err != nil {
			return err
		}
		return g.repo.SetPostCountries(ctx, tx, id, rev, binding)
	})
	if err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

// RetryExtract requeues the terminal-failed extraction of one event's current
// revision: the same job keeps its queue position, stale attempts are
// invalidated and the existing outbox event is re-armed. Repeating the call
// finds no failed job anymore and changes nothing.
func (g *Game) RetryExtract(ctx context.Context, req web.RetryExtractRequest) (any, error) {
	if req.MsgID == 0 || req.Rev <= 0 {
		return nil, errUser("неверное событие")
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		rev, err := g.repo.LatestRevision(ctx, tx, req.MsgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errUser("событие не найдено")
		}
		if err != nil {
			return err
		}
		if rev != int64(req.Rev) {
			return errUser("устаревшую ревизию повторить нельзя: она входит в актуальную сборку")
		}
		jobID, err := g.repo.FailedExtractJob(ctx, tx, req.MsgID, int64(req.Rev))
		if errors.Is(err, pgx.ErrNoRows) {
			return errUser("нет неудавшегося разбора для повторения")
		}
		if err != nil {
			return err
		}
		if err := g.repo.RequeueFailedExtract(ctx, tx, jobID); err != nil {
			return err
		}
		audit.Command(0, 0, 0, 0, req.MsgID, "retry_extract", "ok", map[string]any{"rev": req.Rev})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

// EventAction applies one chronicle action from the panel: edit, delete or
// reprocess. Every action requires the latest revision and the optimistic
// version (the game generation), so a stale button or a double click is
// refused, never applied twice. Nothing here sends anything to Telegram: the
// web revisions are silent, the re-queued extract carries Notify off.
func (g *Game) EventAction(ctx context.Context, req web.EventActionRequest) (any, error) {
	switch req.Action {
	case "edit", "delete", "reprocess":
	default:
		return nil, errUser("неизвестное действие")
	}
	if req.MsgID == 0 || req.Rev <= 0 {
		return nil, errUser("неверное событие")
	}
	if req.Version <= 0 {
		return nil, errUser("укажите текущую версию")
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		gen, err := g.repo.GameGeneration(ctx, tx)
		if err != nil {
			return err
		}
		if gen != req.Version {
			return errUser("версия изменилась: хроника уже пересчитана, обновите страницу")
		}
		last, err := g.repo.LastRevisionState(ctx, tx, req.MsgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errUser("событие не найдено")
		}
		if err != nil {
			return err
		}
		if last.Rev != int64(req.Rev) {
			return errUser("событие уже изменилось: обновите страницу")
		}
		if last.Voided {
			return errUser("событие уже удалено")
		}
		c, err := g.repo.Counters(ctx, tx)
		if err != nil {
			return err
		}
		// The failed extract of the selected revision can be requeued while
		// the queue is blocked; every other action waits for it.
		failedJob := ""
		if req.Action == "reprocess" {
			failedJob, err = g.repo.FailedExtractJob(ctx, tx, req.MsgID, last.Rev)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if c.Ready != c.Head && failedJob == "" {
			return errUser("дождитесь завершения текущей очереди разбора")
		}
		switch req.Action {
		case "edit":
			body := strings.TrimSpace(req.Body)
			if body == "" {
				return errUser("текст события пуст")
			}
			// The client always sends the day for imported and web posts; an
			// explicit change of it turns the revision into a dated one.
			day := strings.TrimSpace(req.Day)
			if day != "" {
				if _, err := time.Parse("2006-01-02", day); err != nil {
					return errUser("неверная дата: нужен формат ГГГГ-ММ-ДД")
				}
			} else {
				day = last.Day
			}
			dayChanged := day != last.Day
			if body == last.Body && !dayChanged {
				return errUser("изменений нет: текст и дата совпадают с текущей редакцией")
			}
			// The next revision keeps the original author, tag and country
			// attribution; the origin marks the host correction.
			if err := g.appendPost(ctx, tx, Post{
				ID: req.MsgID, User: last.AuthorID, Body: body, Origin: "admin",
				Sent: last.Sent, Edited: g.Now(), Country: last.Country,
				SenderTag: last.SenderTag, Dated: last.Dated || dayChanged, Day: day, Silent: true,
			}); err != nil {
				return err
			}
			// Manual host bindings follow the new revision until its own
			// extraction recomputes the author and effect bindings.
			if err := g.repo.CopyPostCountries(ctx, tx, req.MsgID, last.Rev, last.Rev+1); err != nil {
				return err
			}
		case "delete":
			// A void revision: the event leaves the active chronicle, the
			// history stays, the consequences are recalculated.
			if err := g.appendPost(ctx, tx, Post{
				ID: req.MsgID, User: last.AuthorID, Origin: last.Origin,
				Sent: last.Sent, Void: true, Silent: true,
			}); err != nil {
				return err
			}
		case "reprocess":
			if failedJob != "" {
				// The failed parse goes back to the queue in its stored
				// position; the same job, the cached tail refs kept, the
				// reaction flag cleared: a web action never reacts.
				if err := g.repo.RequeueFailedExtractSilent(ctx, tx, failedJob); err != nil {
					return err
				}
			} else {
				// No unfinished extract of the live generation may be in
				// flight: the replay basis must be complete before the
				// generation moves.
				head, _, err := g.repo.AdvanceHead(ctx, tx)
				if err != nil {
					return err
				}
				if err := g.chronicle.ReExtract(ctx, tx, head, req.MsgID, last.Rev); err != nil {
					return err
				}
			}
		}
		// Заявки открытой войны следуют за событием: новая ревизия вводной
		// на edit, исключение из снимка на delete; готовые снимки и итог
		// войны не меняются.
		if err := g.syncEventWar(ctx, tx, req.Action, req.MsgID); err != nil {
			return err
		}
		audit.Command(0, 0, 0, g.webHost(ctx), req.MsgID, "event_"+req.Action, "ok",
			map[string]any{"rev": req.Rev, "version": req.Version})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (g *Game) Countries(ctx context.Context) (any, error) {
	var out []webCountry
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		cs, err := g.repo.CountriesFull(ctx, tx)
		if err != nil {
			return err
		}
		out = toWebCountries(cs)
		return nil
	})
	return map[string]any{"countries": out}, err
}

func (g *Game) AssignCountry(ctx context.Context, code string, playerID int64) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.assignPlayer(ctx, tx, g.webHost(ctx), code, playerID)
		return err
	})
}

func (g *Game) SetCountryActive(ctx context.Context, code string, active bool) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		return g.setCountryActive(ctx, tx, g.webHost(ctx), code, active)
	})
}

func (g *Game) SetNPC(ctx context.Context, code string, enabled bool) error {
	_, err := g.setNPCEnabledTx(ctx, code, enabled)
	return err
}

func (g *Game) setNPCEnabledTx(ctx context.Context, code string, enabled bool) (int64, error) {
	var n int64
	err := g.transaction(ctx, func(tx pgx.Tx) (err error) {
		n, err = g.setNPCEnabled(ctx, tx, g.webHost(ctx), code, enabled)
		return err
	})
	return n, err
}

// Players lists countries, known authors with historical tags and current
// bindings, plus conflicts: one tag bound to several countries or one player
// holding several countries.
func (g *Game) Players(ctx context.Context) (any, error) {
	var out struct {
		Countries []webCountry  `json:"countries"`
		Authors   []web.Player  `json:"authors"`
		Bindings  []web.Binding `json:"bindings"`
		Conflicts []web.Binding `json:"conflicts"`
		NoTag     []int64       `json:"no_tag"`
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		cs, err := g.repo.CountriesFull(ctx, tx)
		if err != nil {
			return err
		}
		out.Countries = toWebCountries(cs)
		out.Authors = []web.Player{}
		out.Bindings = []web.Binding{}
		out.Conflicts = []web.Binding{}
		out.NoTag = []int64{}
		authors, err := g.repo.DistinctAuthors(ctx, tx)
		if err != nil {
			return err
		}
		tags, err := g.repo.ActiveTags(ctx, tx)
		if err != nil {
			return err
		}
		byAuthor := map[int64]string{}
		countryByAuthor := map[int64]string{}
		bound := map[int64]bool{}
		manualBy := map[int64]bool{}
		for _, t := range tags {
			byAuthor[t.PlayerID] = t.Tag
			countryByAuthor[t.PlayerID] = t.Country
			bound[t.PlayerID] = true
			manualBy[t.PlayerID] = t.Manual
			out.Bindings = append(out.Bindings, web.Binding{Tag: t.Tag, Country: t.Country, Player: t.PlayerID})
		}
		counts := map[string]int{}
		for _, b := range out.Bindings {
			counts[b.Tag]++
		}
		for _, b := range out.Bindings {
			if counts[b.Tag] > 1 {
				out.Conflicts = append(out.Conflicts, b)
			}
		}
		holder := map[int64]int{}
		for _, c := range out.Countries {
			if c.PlayerID > 0 {
				holder[c.PlayerID]++
			}
		}
		// A manual binding (source manual/suggest) or a getChatMember hint
		// can fill the display tag of an author whose historical tag was
		// never recorded. The hint is marked separately on the client.
		withoutHistory, err := g.repo.AuthorsWithoutTag(ctx, tx)
		if err != nil {
			return err
		}
		known := map[int64]bool{}
		for _, a := range authors {
			known[a.AuthorID] = a.Tag != ""
		}
		for _, id := range withoutHistory {
			if !known[id] {
				out.NoTag = append(out.NoTag, id)
			}
		}
		names, err := g.repo.AuthorNames(ctx, tx)
		if err != nil {
			return err
		}
		for _, a := range authors {
			tag := a.Tag
			if t := byAuthor[a.AuthorID]; t != "" {
				tag = t
			}
			out.Authors = append(out.Authors, web.Player{
				Author: a.AuthorID, Name: names[a.AuthorID], Tag: tag,
				Country: countryByAuthor[a.AuthorID], Posts: a.Posts, LastSeen: a.LastSeen,
				Bound: bound[a.AuthorID], Manual: manualBy[a.AuthorID],
				Countries: holder[a.AuthorID],
			})
		}
		return nil
	})
	return &out, err
}

// SetTag confirms a manual or suggested binding. It never grants Telegram
// rights: the tag is only metadata stored with events and passed to context.
// Web confirmations are manual by definition — the automatic resolution
// never overwrites them.
func (g *Game) SetTag(ctx context.Context, tag, country string, playerID int64, source string) error {
	tag = strings.TrimSpace(tag)
	if tag == "" || tag == "@" {
		return errUser("укажите тег автора")
	}
	if country != "" {
		country = normalizeCountry(country)
	}
	var names map[int64]string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		// The display name rides along with the observation so the players
		// table shows who the tag belongs to.
		n, err := g.repo.AuthorNames(ctx, tx)
		if err != nil {
			return err
		}
		names = n
		return nil
	})
	if err != nil {
		return err
	}
	return g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.SetManualTag(ctx, tx, tag, country, playerID, g.webHost(ctx)); err != nil {
			return err
		}
		if err := g.repo.RecordTagNamed(ctx, tx, tag, playerID, names[playerID], "manual"); err != nil {
			return err
		}
		// A manual binding with a country and a real player is a real
		// assignment: the owner is set on the country (npc_order cleared,
		// prepared NPC slots cancelled) exactly like a /assign, so the
		// scheduler stops NPC posts for that country. A country already
		// owned by another player is never captured — the binding stays a
		// note only. A binding without a country or player grants nothing.
		if country == "" || playerID <= 0 {
			return nil
		}
		owner, err := g.repo.CountryOwner(ctx, tx, country)
		if err != nil {
			return err
		}
		if owner != 0 && owner != playerID {
			return nil
		}
		if _, err := g.assignPlayer(ctx, tx, g.webHost(ctx), country, playerID); err != nil && !errors.Is(err, countries.ErrInvalidPlayer) {
			return err
		}
		return nil
	})
}

// FetchTagHints pulls the actual current tag of authors from getChatMember
// (ChatMemberMember.tag or ChatMemberAdministrator.custom_title) and stores
// it as a separate display hint. It never rewrites a stored historical
// sender_tag, and the hint is clearly marked as current in the UI.
func (g *Game) FetchTagHints(ctx context.Context, authors []int64) (any, error) {
	if g.Messenger == nil {
		return nil, errUser("Telegram-транспорт недоступен")
	}
	var chat int64
	names := map[int64]string{}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		st, err := g.repo.State(ctx, tx)
		if err != nil {
			return err
		}
		chat = st.Chat
		n, err := g.repo.AuthorNames(ctx, tx)
		if err != nil {
			return err
		}
		names = n
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(authors) == 0 {
		err = g.transaction(ctx, func(tx pgx.Tx) (e error) {
			authors, e = g.repo.AuthorsWithoutTag(ctx, tx)
			return e
		})
		if err != nil {
			return nil, err
		}
	}
	if len(authors) > 100 {
		authors = authors[:100]
	}
	type hint struct {
		Author int64  `json:"author"`
		Tag    string `json:"tag"`
		Error  string `json:"error,omitempty"`
	}
	out := make([]hint, 0, len(authors))
	for _, author := range authors {
		m, err := g.Messenger.GetChatMember(ctx, chat, author)
		if err != nil {
			out = append(out, hint{Author: author, Error: "telegram недоступен"})
			continue
		}
		tag := m.DisplayName()
		if tag == "" {
			out = append(out, hint{Author: author})
			continue
		}
		if err := g.transaction(ctx, func(tx pgx.Tx) error {
			if err := g.repo.SetTagHint(ctx, tx, author, tag); err != nil {
				return err
			}
			// The hint is recorded as an observation with its own source, so
			// it never mixes with a historical message tag. The display name
			// rides along when the author has posted before.
			return g.repo.RecordTagNamed(ctx, tx, tag, author, names[author], "getchatmember")
		}); err != nil {
			out = append(out, hint{Author: author, Error: "не сохранено"})
			continue
		}
		out = append(out, hint{Author: author, Tag: tag})
	}
	return map[string]any{"hints": out}, nil
}

// Knowledge serves the snapshot knowledge view: world facts with their
// sources and real per-country visibility (the same pipeline the NPC context
// uses), computed from stored data only — no model calls.
func (g *Game) Knowledge(ctx context.Context, country, query, day string) (any, error) {
	country = normalizeCountry(country)
	var page *knowledge.KnowledgePage
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		if day == "" {
			d, err := g.repo.GameDay(ctx, tx)
			if err != nil {
				return err
			}
			day = d
		}
		var e error
		page, e = g.knowledgeService().Preview(ctx, tx, day, country, query)
		return e
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (g *Game) knowledgeService() *knowledge.Service {
	return &knowledge.Service{Repo: g.repo, Scenario: g.Scenario, Key: g.hmacKey, Battles: g.battles,
		DynamicEntities: g.dynamicEntities}
}

// dynamicEntities returns the host-created countries in the same shape as the
// scenario entities, so they resolve in contexts and validation.
func (g *Game) dynamicEntities(ctx context.Context, tx pgx.Tx) (map[string][]string, error) {
	rows, err := g.repo.ListTitles(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(rows))
	for _, r := range rows {
		names := append([]string{r.Title}, r.Aliases...)
		out[r.Code] = names
	}
	return out, nil
}

// SuggestTags asks the engine for tag→country proposals over the direct
// request channel. Public material only: tags, text samples, post counts.
func (g *Game) SuggestTags(ctx context.Context) (any, error) {
	var req bus.SandboxTagsRequest
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		cs, err := g.repo.CountriesFull(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range cs {
			req.Countries = append(req.Countries, c.Code)
		}
		authors, err := g.repo.DistinctAuthors(ctx, tx)
		if err != nil {
			return err
		}
		for _, a := range authors {
			texts, err := g.repo.AuthorSampleTexts(ctx, tx, a.AuthorID, 3)
			if err != nil {
				return err
			}
			req.Authors = append(req.Authors, bus.SandboxAuthor{Tag: a.Tag, Texts: texts, Posts: int(a.Posts)})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(req.Authors) == 0 {
		return map[string]any{"suggestions": []any{}}, nil
	}
	var reply bus.SandboxTagsReply
	if err := g.Bus.RequestJSON(ctx, bus.SandboxTagsSubject, &req, &reply, 5*time.Minute); err != nil {
		return nil, errUser("движок недоступен: " + err.Error())
	}
	if !reply.OK {
		return nil, errUser("движок отклонил запрос: " + reply.Error)
	}
	return map[string]any{"suggestions": reply.Suggestions}, nil
}

// sandboxParty resolves a free-form country name (a code, a dictionary name,
// a catalog title or alias) to a canonical code and a friendly display title.
// It is read-only: an unknown name derives a code locally and never creates
// or renames a catalog entry from the sandbox.
func (g *Game) sandboxParty(ctx context.Context, tx pgx.Tx, name string) (code, title string, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", errUser("сторона не указана")
	}
	if c, ok := dictionaryCountry(name); ok {
		code = normalizeTagCode(c)
	} else if code, err = g.repo.TitleByTag(ctx, tx, name); err != nil {
		return "", "", err
	} else if code == "" {
		code = sandboxCountryCode(name)
	}
	if code == "" {
		return "", "", errUser("не удалось определить страну: " + name)
	}
	rows, err := g.repo.ListTitles(ctx, tx)
	if err != nil {
		return "", "", err
	}
	title = name
	for _, r := range rows {
		if r.Code == code {
			title = r.Title
			break
		}
	}
	return code, title, nil
}

// appendUnique adds a name once; the catalog title and an alias may repeat.
func appendUnique(list []string, name string) []string {
	name = strings.TrimSpace(name)
	if name == "" || slices.Contains(list, name) {
		return list
	}
	return append(list, name)
}

// sandboxCountryCode derives a code from a free-form name the same way the
// catalog does (Latin uppercased, Cyrillic transliterated) without storing it.
func sandboxCountryCode(title string) string {
	var cyr = map[rune]string{
		'А': "A", 'Б': "B", 'В': "V", 'Г': "G", 'Д': "D", 'Е': "E", 'Ж': "ZH",
		'З': "Z", 'И': "I", 'Й': "Y", 'К': "K", 'Л': "L", 'М': "M", 'Н': "N",
		'О': "O", 'П': "P", 'Р': "R", 'С': "S", 'Т': "T", 'У': "U", 'Ф': "F",
		'Х': "KH", 'Ц': "TS", 'Ч': "CH", 'Ш': "SH", 'Щ': "SHCH", 'Ъ': "", 'Ы': "Y",
		'Ь': "", 'Э': "E", 'Ю': "YU", 'Я': "YA",
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(title)) {
		switch {
		case r >= 'A' && r <= 'Z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteString(cyr[r])
		}
	}
	code := b.String()
	if len(code) > 16 {
		code = code[:16]
	}
	return code
}

// sandboxPublicState builds the sandbox state from the current snapshot:
// only the public facts of the two sides that are active on the day, the
// agreements naming them, the places they control (a control fact naming the
// party code) with the facts of those places, and the related world reports.
// Reports keep their «report» status — they stay unconfirmed. Facts of other
// subjects, the scenario demo entries (SC.*) and anything not valid on the
// day never enter the sandbox.
func sandboxPublicState(w domain.World, day, partyA, partyB, version string) []domain.Fact {
	party := map[string]bool{partyA: true, partyB: true}
	inParty := func(value string) bool {
		for _, p := range strings.Split(value, ",") {
			if party[strings.TrimSpace(p)] {
				return true
			}
		}
		return false
	}
	// Demo facts never travel, whichever side they mention. The training
	// scenario (training-1936-v1) marks its nine demo facts by Ref (SC.GB,
	// SC.R7…) while the subject itself stays real (GB.cabinet, R7): those
	// go out by Ref. Any other subject spelled SC.* goes out by subject.
	// Real evidence refs (E*, S*) are never filtered.
	training := version == "training-1936-v1"
	demo := func(f domain.Fact) bool {
		return strings.HasPrefix(f.Subject, "SC.") || training && strings.HasPrefix(f.Ref, "SC.")
	}
	var out []domain.Fact
	// Places controlled by either side, so the related facts of those
	// objects (defense, state…) travel with the control fact.
	controlled := map[string]bool{}
	for _, f := range w.At(day) {
		if !demo(f) && f.Key == "control" && party[strings.TrimSpace(f.Value)] {
			controlled[f.Subject] = true
		}
	}
	related := func(f domain.Fact) bool {
		owner, _, _ := strings.Cut(f.Subject, ".")
		return party[owner] || controlled[f.Subject] || f.Key == "parties" && inParty(f.Value)
	}
	for _, f := range w.At(day) {
		if !demo(f) && related(f) {
			out = append(out, f)
		}
	}
	for _, r := range w.Reports {
		if r.Since > day || r.Until != "" && day >= r.Until {
			continue
		}
		if !demo(r) && related(r) {
			out = append(out, r)
		}
	}
	return out
}

// SandboxBattle builds an isolated Round from hand-entered briefs and sends
// it to the engine over the direct request subject. Nothing touches game
// storage, JetStream or Telegram; the result stays in this reply. Parties
// travel as canonical codes; the friendly names ride in the entity catalog.
// Without «use current day» only the briefs are sent; with it, only the
// public context of the two parties from the snapshot enters the sandbox —
// never scenario demo facts, foreign subjects or hidden material.
func (g *Game) SandboxBattle(ctx context.Context, req web.SandboxBattleRequest) (*web.SandboxBattleResult, error) {
	if strings.TrimSpace(req.BriefA) == "" || strings.TrimSpace(req.BriefB) == "" {
		return nil, errUser("нужны вводные обеих сторон")
	}
	day := g.Now().Format("2006-01-02")
	var (
		partyA, partyB string
		titleA, titleB string
		state          []domain.Fact
		entities       map[string][]string
	)
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		if partyA, titleA, e = g.sandboxParty(ctx, tx, req.PartyA); e != nil {
			return e
		}
		if partyB, titleB, e = g.sandboxParty(ctx, tx, req.PartyB); e != nil {
			return e
		}
		if partyA == partyB {
			return errUser("стороны должны различаться")
		}
		// Optional real state: read the current projection snapshot. This is
		// a plain DB read, not a model call, and it never grants private
		// material or another side's facts.
		if req.UseCurrentDay {
			st, err := g.repo.State(ctx, tx)
			if err != nil {
				return err
			}
			raw, err := g.repo.SnapshotFacts(ctx, tx, st.Head)
			if err != nil {
				return errUser("снимок состояния ещё не готов")
			}
			var w domain.World
			if json.Unmarshal(raw, &w) != nil {
				return errUser("снимок состояния повреждён")
			}
			day = st.Day
			state = sandboxPublicState(w, day, partyA, partyB, g.Scenario.Version)
		}
		// The model sees the dynamic catalog names only: no scenario demo
		// entities and no tutorial geography.
		rows, err := g.repo.ListTitles(ctx, tx)
		if err != nil {
			return err
		}
		entities = make(map[string][]string, len(rows)+2)
		for _, r := range rows {
			names := append([]string{r.Title}, r.Aliases...)
			entities[r.Code] = nil
			for _, n := range names {
				entities[r.Code] = appendUnique(entities[r.Code], n)
			}
		}
		entities[partyA] = appendUnique(entities[partyA], titleA)
		entities[partyB] = appendUnique(entities[partyB], titleB)
		return nil
	})
	if err != nil {
		return nil, err
	}
	a := domain.Source{ID: "SB_A", Text: req.BriefA, Country: partyA, Date: day}
	b := domain.Source{ID: "SB_B", Text: req.BriefB, Country: partyB, Date: day}
	in := domain.Input{
		Context: domain.Context{
			Version: g.Scenario.Version, Date: day, Entities: entities, Keys: domain.Keys,
			State: state, Evidence: []domain.Source{a, b},
		},
		Round: &domain.Round{
			A: []domain.Source{a}, B: []domain.Source{b},
			Pools: []domain.Pool{}, PartyA: partyA, PartyB: partyB,
		},
	}
	input, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var reply bus.SandboxBattleReply
	if err := g.Bus.RequestJSON(ctx, bus.SandboxSubject, &bus.SandboxBattleRequest{Input: input}, &reply, 14*time.Minute); err != nil {
		return nil, errUser("движок недоступен: " + err.Error())
	}
	return &web.SandboxBattleResult{Result: reply.Result, Cost: reply.Cost, Error: reply.Error}, nil
}

func (g *Game) Stats(ctx context.Context) (any, error) {
	return g.ProjectStats(ctx)
}

func (g *Game) Journal(ctx context.Context) (any, error) {
	var events []web.EventRow
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := g.repo.WebEvents(ctx, tx, nil, "", time.Time{}, time.Time{}, 0, 100)
		if err != nil {
			return err
		}
		events = toWebEvents(rows)
		if events == nil {
			events = []web.EventRow{}
		}
		return nil
	})
	return map[string]any{"events": events}, err
}

// webHost returns the acting Telegram host from the web layer context; the
// primary owner when absent (tests, direct calls).
func (g *Game) webHost(ctx context.Context) int64 {
	if id := web.HostFrom(ctx); id != 0 {
		return id
	}
	return g.Config.Admin
}

// errUser marks a user-facing message; the web layer prints it as is.
type errUser string

func (e errUser) Error() string { return string(e) }

var _ = fmt.Sprintf

// CountryTitles lists the full country catalog: scenario seeds merged with
// host-created entries and their titles/aliases.
func (g *Game) CountryTitles(ctx context.Context) (any, error) {
	var out struct {
		Titles []web.CountryTitle `json:"titles"`
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := g.repo.ListTitles(ctx, tx)
		if err != nil {
			return err
		}
		out.Titles = []web.CountryTitle{}
		for _, r := range rows {
			out.Titles = append(out.Titles, web.CountryTitle{Code: r.Code, Title: r.Title, Aliases: r.Aliases, Legacy: r.Legacy})
		}
		return nil
	})
	return &out, err
}

// AddCountryTitle creates a country entry from a host-provided title. The
// code is derived by the system; the entry never auto-enables an NPC.
func (g *Game) AddCountryTitle(ctx context.Context, title string) (any, error) {
	var code string
	err := g.transaction(ctx, func(tx pgx.Tx) (err error) {
		// The single resolver: dictionary codes win, existing entries under
		// other aliases are reused instead of duplicated.
		code, err = g.resolveCountryName(ctx, tx, title)
		if err != nil {
			return err
		}
		// Register it in the game's country table so assignment and NPC
		// switches work, without an NPC order and disabled.
		return g.repo.EnsureCountryRow(ctx, tx, code, strings.TrimSpace(title))
	})
	if err != nil {
		return nil, err
	}
	audit.Command(0, 0, 0, g.webHost(ctx), 0, "country_add", "applied", map[string]any{"code": code, "title": strings.TrimSpace(title)})
	return map[string]any{"code": code}, nil
}

// ReleaseCountry frees a country from its player through the web UI: the
// owner is cleared, active bindings are deactivated, prepared NPC slots are
// cancelled and the config revision is bumped. The country can be
// re-assigned or enabled as NPC afterwards. Only a trusted host may release.
func (g *Game) ReleaseCountry(ctx context.Context, code string) (any, error) {
	code = normalizeCountry(code)
	if code == "" {
		return nil, errUser("страна не указана")
	}
	var former int64
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		former, e = g.repo.ReleaseCountry(ctx, tx, code)
		return e
	})
	if err != nil {
		return nil, err
	}
	audit.Command(0, 0, 0, g.webHost(ctx), 0, "country_release", "applied",
		map[string]any{"country": code, "former_player": former})
	return map[string]any{"code": code, "former_player": former, "released": former != 0}, nil
}

// RenameCountryTitle renames an entry; the code stays stable so existing
// assignments and events keep working.
func (g *Game) RenameCountryTitle(ctx context.Context, code, title string) error {
	if strings.TrimSpace(title) == "" {
		return errUser("название пустое")
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.RenameTitle(ctx, tx, code, strings.TrimSpace(title))
	})
	if err != nil {
		return err
	}
	audit.Command(0, 0, 0, g.webHost(ctx), 0, "country_rename", "applied", map[string]any{"code": code})
	return nil
}

// DeleteCountryTitle removes a host-created entry. Scenario seeds stay.
func (g *Game) DeleteCountryTitle(ctx context.Context, code string) error {
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.DeleteTitle(ctx, tx, code)
	})
	if err != nil {
		return err
	}
	audit.Command(0, 0, 0, g.webHost(ctx), 0, "country_delete", "applied", map[string]any{"code": code})
	return nil
}

// ServeLLMLog consumes the closed JetStream journal subject and stores every
// record with its unique attempt id. Messages are acknowledged only after the
// database write commits, so a game restart replays everything not yet
// stored; the durable pull consumer keeps the subject independent of any
// live subscription. Tampered or unknown payloads are acknowledged without
// storage; a storage failure leaves the message pending for a bounded redelivery.
func (g *Game) ServeLLMLog(ctx context.Context) {
	if g.Bus == nil || g.Bus.NC == nil {
		return
	}
	c, err := g.Bus.JS.Consumer(ctx, bus.LLMLog, "llmlog")
	if err != nil {
		audit.Command(0, 0, 0, 0, 0, "llmlog_subscribe", "failed", nil)
		return
	}
	store := func(m js.Msg) bool {
		// Body chunks arrive after the metadata record of the same attempt.
		if llmlog.IsChunk(m.Data()) {
			var chunk llmlog.Chunk
			if json.Unmarshal(m.Data(), &chunk) != nil || chunk.AttemptID == "" {
				return true
			}
			if (chunk.Field != llmlog.FieldRequest && chunk.Field != llmlog.FieldResponse) || chunk.Part <= 0 {
				return true
			}
			if err := g.transaction(ctx, func(tx pgx.Tx) error {
				return g.repo.StoreLLMCallPart(ctx, tx, chunk.AttemptID, chunk.Field, chunk.Part, chunk.Text)
			}); err != nil {
				audit.Command(0, 0, 0, 0, 0, "llmlog_part", "failed", nil)
				return false
			}
			return true
		}
		rec, ok := llmlog.Parse(m.Data())
		if !ok {
			return true
		}
		err := g.transaction(ctx, func(tx pgx.Tx) error {
			// Defense in depth: the engine redacts, the store redacts again.
			return g.repo.StoreLLMCall(ctx, tx, rec.AttemptID, rec.StartedAt, rec.FinishedAt,
				rec.Model, rec.Stage, rec.Task, rec.Status, rec.HTTPStatus,
				llmlog.Redact(rec.RequestBody), llmlog.Redact(rec.ResponseBody), rec.Error,
				rec.TokensIn, rec.TokensOut, rec.CostUSD, rec.DurationMS,
				rec.RequestParts, rec.ResponseParts,
				rec.TraceID, rec.ToolCallID, rec.ToolName, rec.ParentAttemptID)
		})
		if err != nil {
			// Diagnose without echoing bodies.
			audit.Command(0, 0, 0, 0, 0, "llmlog_store", "failed", nil)
			return false
		}
		return true
	}
	// Serial processing, one message at a time: the ack fires only after the
	// store committed, and MaxAckPending bounds the redelivery burst.
	consume, err := c.Consume(func(m js.Msg) {
		if store(m) {
			_ = m.DoubleAck(context.WithoutCancel(ctx))
		} else {
			_ = m.NakWithDelay(2 * time.Second)
		}
	}, js.PullMaxMessages(1), js.ConsumeErrHandler(func(_ js.ConsumeContext, cerr error) {
		if cerr != nil && cerr != nats.ErrTimeout && cerr != nats.ErrConsumerNotActive {
			audit.Command(0, 0, 0, 0, 0, "llmlog_fetch", "failed", nil)
		}
	}))
	if err != nil {
		audit.Command(0, 0, 0, 0, 0, "llmlog_subscribe", "failed", nil)
		return
	}
	go func() {
		<-ctx.Done()
		consume.Stop()
	}()
}

// LLMCalls lists journal rows for the web panel, filtered and paginated.
func (g *Game) LLMCalls(ctx context.Context, f web.LLMCallFilter) (any, error) {
	var from, to time.Time
	var err error
	if f.From != "" {
		from, err = time.Parse(time.RFC3339, f.From)
		if err != nil {
			return nil, errUser("неверная дата from")
		}
	}
	if f.To != "" {
		to, err = time.Parse(time.RFC3339, f.To)
		if err != nil {
			return nil, errUser("неверная дата to")
		}
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	var rows []postgres.LLMCallRow
	err = g.transaction(ctx, func(tx pgx.Tx) (e error) {
		rows, e = g.repo.ListLLMCalls(ctx, tx, from, to, f.Stage, f.Task, f.Status, f.TraceID, f.Limit, f.Offset)
		return e
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"calls": rows}, nil
}

// LLMCall returns one full record. Viewing is audited without the bodies.
// Oversized bodies are assembled from their stored parts.
func (g *Game) LLMCall(ctx context.Context, id string) (any, error) {
	var out postgres.LLMCallFull
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		out, e = g.repo.GetLLMCall(ctx, tx, id)
		if e != nil {
			return e
		}
		// Oversized bodies are assembled from their stored parts; the
		// expected count comes from the metadata head (0 means the body
		// travels whole inside the row). Chunk assembly validates the part
		// count 1..n without holes; a lost part is corruption and is
		// surfaced, not silently joined.
		reqParts, respParts := out.ExpectedParts()
		if msg, e := g.joinLLMBody(ctx, tx, id, llmlog.FieldRequest, reqParts, &out.RequestBody, "тело запроса неполное"); e != nil {
			return e
		} else if msg != "" {
			out.Status = "incomplete"
			out.Error = msg
		}
		if msg, e := g.joinLLMBody(ctx, tx, id, llmlog.FieldResponse, respParts, &out.ResponseBody, "тело ответа неполное"); e != nil {
			return e
		} else if msg != "" {
			out.Status = "incomplete"
			out.Error = msg
		}
		return nil
	})
	if err != nil {
		return nil, errUser("запись не найдена")
	}
	audit.Command(0, 0, 0, g.webHost(ctx), 0, "llmlog_view", "applied", map[string]any{"attempt": id})
	return out, nil
}

// joinLLMBody reassembles one split body field from its stored parts. When
// the head expects no parts the row body is kept as stored. A SQL error is
// returned; a missing or duplicated part yields a non-empty corruption
// message without text loss being hidden.
func (g *Game) joinLLMBody(ctx context.Context, tx pgx.Tx, id, field string, expected int, body *string, label string) (string, error) {
	if expected <= 0 {
		return "", nil
	}
	parts, err := g.repo.LLMCallParts(ctx, tx, id, field)
	if err != nil {
		return "", err
	}
	chunks := make([]llmlog.Chunk, 0, len(parts))
	for _, p := range parts {
		chunks = append(chunks, llmlog.Chunk{Part: p.Part, Parts: expected, Text: p.Text})
	}
	joined, jerr := llmlog.JoinChunks(chunks)
	if jerr != nil {
		return label + ": " + jerr.Error(), nil
	}
	*body = joined
	return "", nil
}

// replaceNPCList applies a host-authored NPC country list, one name per line.
// Every listed name gets a country entry (created when missing) with the NPC
// enabled; previously enabled countries missing from the list are disabled.
// Owners are never touched: assigned countries keep their players and simply
// stop hosting the network while assigned.
func (g *Game) replaceNPCList(ctx context.Context, tx pgx.Tx, actor int64, lines []string) (replaced, created int, err error) {
	if !g.IsAdmin(actor) {
		return 0, 0, ErrForbidden
	}
	seen := map[string]bool{}
	for _, name := range lines {
		// The single resolver: no duplicates under aliases.
		code, err := g.resolveCountryName(ctx, tx, name)
		if err != nil {
			return 0, 0, err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, code, strings.TrimSpace(name)); err != nil {
			return 0, 0, err
		}
		if _, err := g.repo.SetNPCEnabled(ctx, tx, code, true); err != nil {
			return 0, 0, err
		}
		if !seen[code] {
			seen[code] = true
			replaced++
		}
	}
	// Countries not in the list stop hosting the network; their rows and
	// assignments stay.
	enabled, err := g.repo.NPCEnabledCodes(ctx, tx)
	if err != nil {
		return 0, 0, err
	}
	for _, code := range enabled {
		if !seen[code] {
			if _, err := g.repo.SetNPCEnabled(ctx, tx, code, false); err != nil {
				return 0, 0, err
			}
		}
	}
	if err := g.repo.BumpConfig(ctx, tx); err != nil {
		return 0, 0, err
	}
	audit.Command(0, 0, 0, actor, 0, "npc_list", "applied", map[string]any{"count": replaced})
	return replaced, created, nil
}

// NPCList returns the current NPC list as one name per line for the textarea.
func (g *Game) NPCList(ctx context.Context) (any, error) {
	var lines []string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		codes, err := g.repo.NPCEnabledCodes(ctx, tx)
		if err != nil {
			return err
		}
		titles, err := g.repo.ListTitles(ctx, tx)
		if err != nil {
			return err
		}
		titleByCode := map[string]string{}
		for _, t := range titles {
			titleByCode[t.Code] = t.Title
		}
		for _, c := range codes {
			lines = append(lines, titleByCode[c])
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if lines == nil {
		lines = []string{}
	}
	return map[string]any{"list": strings.Join(lines, "\n")}, nil
}

// SetNPCList replaces the NPC list from a multi-line textarea.
func (g *Game) SetNPCList(ctx context.Context, list string) (any, error) {
	lines := npcListLines(list)
	if len(lines) == 0 {
		return nil, errUser("список пуст")
	}
	var replaced int
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		var err error
		replaced, _, err = g.replaceNPCList(ctx, tx, g.webHost(ctx), lines)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]int{"count": replaced}, nil
}

// ParseStatus reports the post parse state for the overview: one status per
// message with a scheduled extraction, plus summary counts. Import state is
// reported separately; this is the post pipeline.
func (g *Game) ParseStatus(ctx context.Context) (any, error) {
	var byMsg map[string]string
	pending, active, done, failed := 0, 0, 0, 0
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		byMsg, e = g.repo.ParseStatusByMsg(ctx, tx)
		return e
	})
	if err != nil {
		return nil, err
	}
	for _, st := range byMsg {
		switch st {
		case "pending":
			pending++
		case "active":
			active++
		case "done", "accepted", "sending":
			done++
		case "failed", "superseded", "missed", "unknown":
			failed++
		}
	}
	return map[string]any{
		"posts":   byMsg,
		"pending": pending,
		"active":  active,
		"done":    done,
		"failed":  failed,
		"total":   len(byMsg),
	}, nil
}

// dynamicEntitiesTx merges host-created countries into the scenario entities
// for model contexts and validation.
func (g *Game) dynamicEntitiesTx(ctx context.Context, tx pgx.Tx) (map[string][]string, error) {
	rows, err := g.repo.ListTitles(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(rows))
	for _, r := range rows {
		out[r.Code] = append([]string{r.Title}, r.Aliases...)
	}
	return out, nil
}

// ResolveUnknownTag asks the engine for a country proposal behind a tag the
// dictionary and the catalog do not know. The proposal is stored as a
// pending suggestion for the host: nothing is bound, no rights granted, and
// the game state is untouched until a host confirms it manually.
func (g *Game) ResolveUnknownTag(ctx context.Context, req web.UnknownTagRequest) (any, error) {
	tag := strings.TrimSpace(req.Tag)
	if tag == "" {
		return nil, errUser("тег пустой")
	}
	// Known names are resolved locally, without a model call.
	if code, ok := dictionaryCountry(tag); ok {
		return map[string]any{"tag": tag, "code": normalizeTagCode(code), "known": true}, nil
	}
	var known string
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		var e error
		known, e = g.repo.TitleByTag(ctx, tx, tag)
		return e
	}); err == nil && known != "" {
		return map[string]any{"tag": tag, "code": known, "known": true}, nil
	}
	if positionLike(tag) {
		return map[string]any{"tag": tag, "code": "", "known": false, "reason": "должность, а не страна"}, nil
	}
	// The engine proposal: sample texts stay public, the author id travels
	// only for attribution.
	var texts []string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		samples, err := g.repo.AuthorSampleTexts(ctx, tx, req.Author, 3)
		if err != nil {
			return err
		}
		texts = samples
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		texts = req.Texts
	}
	// Propose mode: the model may name a country outside the catalog (e.g.
	// «Германский рейх», «Османская империя»); the host confirms it manually
	// through AddCountryTitle, which creates the entry. No binding and no
	// rights happen here.
	modelReq := bus.SandboxTagsRequest{
		Countries: []string{"__propose__"},
		Authors:   []bus.SandboxAuthor{{Tag: tag, Texts: texts}},
	}
	var reply bus.SandboxTagsReply
	if err := g.Bus.RequestJSON(ctx, bus.SandboxTagsSubject, &modelReq, &reply, 5*time.Minute); err != nil {
		return nil, errUser("движок недоступен: " + err.Error())
	}
	if !reply.OK {
		return nil, errUser("движок отклонил запрос: " + reply.Error)
	}
	proposal := ""
	reason := ""
	if len(reply.Suggestions) > 0 {
		proposal = strings.TrimSpace(reply.Suggestions[0].Country)
		reason = reply.Suggestions[0].Reason
	}
	out := map[string]any{
		"tag": tag, "known": false, "pending": true,
	}
	if proposal == "" {
		out["code"] = ""
		out["reason"] = "модель не распознала страну" + suffixReason(reason)
	} else {
		// A dictionary name maps to its historical code for the display.
		if code, ok := dictionaryCountry(proposal); ok {
			proposal = normalizeTagCode(code)
		}
		out["code"] = proposal
		out["reason"] = reason
	}
	return out, nil
}

func suffixReason(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + reason
}

// toWars maps the repo rows to the panel DTO; the status text and the
// calculation state stay server-resolved so the frontend stays dumb.
func toWars(rows []postgres.WarListRow) []web.WarRow {
	out := make([]web.WarRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, web.WarRow{
			Thread: r.Thread, Title: r.Title, No: r.No, Round: r.Round,
			PartyA: r.PartyA, PartyB: r.PartyB, Status: r.Status,
			CalcDay: r.CalcDay, CalcStatus: r.CalcStatus, Result: r.ResultBody,
		})
	}
	return out
}

func toWarDetail(d *postgres.WarDetail) web.WarDetail {
	return web.WarDetail{
		Thread: d.Thread, Title: d.Title, No: d.No, Round: d.Round,
		PartyA: d.PartyA, PartyB: d.PartyB, Status: d.Status,
		GameDay: d.GameDay, CalcDay: d.CalcDay, CalcStatus: d.CalcStatus,
		Inputs: toWarInputs(d.Inputs), Frozen: toWarInputs(d.Frozen),
		Calc: d.Calc, RawCalc: d.RawCalc, Result: d.ResultBody,
	}
}

func toWarInputs(rows []postgres.WarInput) []web.WarInput {
	out := make([]web.WarInput, 0, len(rows))
	for _, r := range rows {
		out = append(out, web.WarInput{Side: r.Side, Body: r.Body, Day: r.Day,
			Msg: r.Msg, Rev: r.Rev, Part: r.Part, Round: r.Round, Country: r.Country,
			Effects: decodeEffects(r.Effects), Unresolved: decodeUnresolved(r.Unresolved)})
	}
	return out
}

// Wars lists every conflict for the read-only wars screen.
func (g *Game) Wars(ctx context.Context) (any, error) {
	var out []web.WarRow
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		rows, e := g.repo.WarsList(ctx, tx)
		if e != nil {
			return e
		}
		out = toWars(rows)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"wars": out}, nil
}

// War returns the read-only detail of one conflict topic.
func (g *Game) War(ctx context.Context, thread int64) (any, error) {
	var out *web.WarDetail
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		d, e := g.repo.WarDetail(ctx, tx, thread)
		if e != nil {
			return e
		}
		w := toWarDetailWithDecision(ctx, g, tx, d)
		out = &w
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// WarCalculate starts one calculation of the conflict on behalf of the web
// host: the same service path the Telegram action uses, with the session's
// Telegram id as the initiator when the web layer supplied one — the
// private draft goes to the acting host. A calculation already in flight
// refuses a duplicate; the round without two decided sides or without any
// events refuses too.
func (g *Game) WarCalculate(ctx context.Context, thread int64) (any, error) {
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.freezeRound(ctx, tx, thread, 0)
		return err
	})
	switch {
	case err == nil:
	case strings.Contains(err.Error(), "already_running"):
		return nil, errUser("расчёт уже идёт: дождитесь завершения")
	case strings.Contains(err.Error(), "no_parties"):
		return nil, errUser("стороны конфликта не определены")
	case strings.Contains(err.Error(), "no_inputs"):
		return nil, errUser("событий войны нет")
	case strings.Contains(err.Error(), "round_not_open"):
		return nil, errUser("война уже завершена")
	case strings.Contains(err.Error(), "no_snapshot"):
		return nil, errUser("снимок мира ещё не собран: повторите позже")
	default:
		return nil, err
	}
	return map[string]any{"ok": true, "status": "running"}, nil
}
