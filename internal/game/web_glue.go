// The web provider glue. It adapts Game internals to the web.Provider
// interface: read-only overview queries, host corrections, players and tags,
// the isolated sandbox battle and the Telegram Desktop import pipeline.
package game

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/knowledge"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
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
			Country: r.Country, Origin: r.Origin, Body: r.Body, AuthorID: r.AuthorID, SenderTag: r.SenderTag,
		})
	}
	return out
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
		events, err := g.repo.WebEvents(ctx, tx, "", "", time.Time{}, time.Time{}, 200)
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
	var events []web.EventRow
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := g.repo.WebEvents(ctx, tx, normalizeCountry(f.Country), f.Query, from, to, limit)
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
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		// Synthetic IDs decrease below zero and never collide with Telegram.
		id, err := g.repo.NextWebEventID(ctx, tx)
		if err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{
			ID: id, User: g.Config.Admin, Body: body, Origin: "admin",
			Country: normalizeCountry(req.Country), Sent: g.Now(),
		})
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
		_, err := g.assignPlayer(ctx, tx, g.Config.Admin, code, playerID)
		return err
	})
}

func (g *Game) SetCountryActive(ctx context.Context, code string, active bool) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		return g.setCountryActive(ctx, tx, g.Config.Admin, code, active)
	})
}

func (g *Game) SetNPC(ctx context.Context, code string, enabled bool) error {
	_, err := g.setNPCEnabledTx(ctx, code, enabled)
	return err
}

func (g *Game) setNPCEnabledTx(ctx context.Context, code string, enabled bool) (int64, error) {
	var n int64
	err := g.transaction(ctx, func(tx pgx.Tx) (err error) {
		n, err = g.setNPCEnabled(ctx, tx, g.Config.Admin, code, enabled)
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
		bound := map[int64]bool{}
		for _, t := range tags {
			byAuthor[t.PlayerID] = t.Tag
			bound[t.PlayerID] = true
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
		for _, a := range authors {
			tag := a.Tag
			if t := byAuthor[a.AuthorID]; t != "" {
				tag = t
			}
			out.Authors = append(out.Authors, web.Player{
				Author: a.AuthorID, Tag: tag, Posts: a.Posts, LastSeen: a.LastSeen,
				Bound: bound[a.AuthorID], Countries: holder[a.AuthorID],
			})
		}
		return nil
	})
	return &out, err
}

// SetTag confirms a manual or suggested binding. It never grants Telegram
// rights: the tag is only metadata stored with events and passed to context.
func (g *Game) SetTag(ctx context.Context, tag, country string, playerID int64, source string) error {
	if country != "" {
		country = normalizeCountry(country)
	}
	return g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.SetTag(ctx, tx, tag, country, playerID, g.Config.Admin, source)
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
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		st, err := g.repo.State(ctx, tx)
		if err != nil {
			return err
		}
		chat = st.Chat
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
			return g.repo.SetTagHint(ctx, tx, author, tag)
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
	return &knowledge.Service{Repo: g.repo, Scenario: g.Scenario, Key: g.hmacKey, Battles: g.battles}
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

// SandboxBattle builds an isolated Round from hand-entered briefs and sends
// it to the engine over the direct request subject. Nothing touches game
// storage, JetStream or Telegram; the result stays in this reply.
func (g *Game) SandboxBattle(ctx context.Context, req web.SandboxBattleRequest) (*web.SandboxBattleResult, error) {
	if strings.TrimSpace(req.BriefA) == "" || strings.TrimSpace(req.BriefB) == "" {
		return nil, errUser("нужны вводные обеих сторон")
	}
	a := domain.Source{ID: "SB_A", Text: req.BriefA, Country: normalizeCountry(req.PartyA), Date: g.Now().Format("2006-01-02")}
	b := domain.Source{ID: "SB_B", Text: req.BriefB, Country: normalizeCountry(req.PartyB), Date: a.Date}
	in := domain.Input{
		Context: domain.Context{
			Version: g.Scenario.Version, Date: a.Date, Entities: g.Scenario.Entities,
			Places: g.Scenario.Places, Keys: domain.Keys, Evidence: []domain.Source{a, b},
		},
		Round: &domain.Round{
			A: []domain.Source{a}, B: []domain.Source{b},
			Pools:  append(g.parsePools("A", req.PoolsA), g.parsePools("B", req.PoolsB)...),
			PartyA: req.PartyA, PartyB: req.PartyB,
		},
	}
	// Optional real state: read the current projection snapshot. This is a
	// plain DB read, not a model call, and it never grants private material.
	if req.UseCurrentDay {
		err := g.transaction(ctx, func(tx pgx.Tx) error {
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
			in.Context.Date = st.Day
			in.Context.State = w.Facts
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(req.ManualState) != "" {
		in.Context.State = append(in.Context.State, domain.Fact{Key: "state", Subject: "sandbox", Value: req.ManualState})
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
		rows, err := g.repo.WebEvents(ctx, tx, "", "", time.Time{}, time.Time{}, 100)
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

// errUser marks a user-facing message; the web layer prints it as is.
type errUser string

func (e errUser) Error() string { return string(e) }

var _ = fmt.Sprintf
