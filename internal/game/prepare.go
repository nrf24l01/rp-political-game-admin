package game

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
)

func (g *Game) notify(code, reason string) {
	if g.Messenger == nil {
		return
	}
	dm, err := g.repo.AdminDM(context.Background(), g.DB)
	if err != nil || dm == 0 {
		return
	}
	name := "alert_failed"
	if code == "stale" {
		name = "alert_stale"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = g.Messenger.Send(ctx, telegram.Out{Chat: dm, Text: menus.Text(name, menus.Data{"Reason": reason})})
}

func (g *Game) mark(msg int64, partial bool) {
	// A web event has a synthetic negative id: there is no message to react
	// to, and Telegram would reject the call.
	if g.Messenger == nil || msg <= 0 {
		return
	}
	// Parsing and chronicle rebuild stay silent in the group: a reaction
	// acknowledges the post, and no text confirmation is sent. The parse
	// status remains available on request (the menu and the web panel).
	if !g.allowReaction() {
		return
	}
	chat, _, err := g.repo.Binding(context.Background(), g.DB)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := g.Messenger.React(ctx, chat, msg, "👍"); err != nil {
		// A rejected reaction never interrupts the game and is logged
		// without the message text or any credentials.
		metrics.Error("telegram", "reaction_rejected")
		slog.Warn("reaction_rejected", "chat", chat, "msg", msg)
	}
}

// allowReaction reads the single source of truth: the telegram.reactions
// config setting.
func (g *Game) allowReaction() bool { return g.Config.Reactions }

func (g *Game) prepare(ctx context.Context, tx pgx.Tx, r *Run) ([]byte, error) {
	st, err := g.repo.State(ctx, tx)
	if err != nil {
		return nil, err
	}
	head, day := st.Head, st.Day
	entities := g.Scenario.Entities
	var codes []string
	if dyn, derr := g.dynamicEntitiesTx(ctx, tx); derr == nil && dyn != nil {
		entities, codes = domain.MergeEntities(g.Scenario.Entities, dyn)
	}
	in := domain.Input{Context: domain.Context{Version: g.Scenario.Version, Date: day, Entities: entities, Countries: codes, Places: g.Scenario.Places, Keys: domain.Keys}}
	switch r.Job.Kind {
	case bus.Extract:
		src, err := g.source(ctx, tx, r.Meta)
		if err != nil {
			return nil, err
		}
		// A war-post record is a public chronicle of statements: only a
		// positive Telegram message id is classified; a negative one (an
		// import) is never restricted.
		if r.Meta.Msg > 0 {
			war, werr := g.repo.IsWarPost(ctx, tx, r.Meta.Msg)
			if werr != nil {
				return nil, werr
			}
			src.WarPost = war
		}
		in.Date, in.Source = src.Date, &src
		raw, err := g.repo.ProjectionState(ctx, tx, r.Generation, r.Meta.Position-1)
		if err != nil {
			return nil, ErrPending
		}
		var state projection
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, err
		}
		in.State = state.World.At(src.Date)
		in.Evidence = []domain.Source{src}
		r.Job.Expected.Snapshot = uint64(r.Meta.Position - 1)
	case bus.Answer:
		q, err := g.repo.QuestionByID(ctx, tx, r.Job.InputId)
		if err != nil {
			return nil, ErrInvalid
		}
		text := q.Text
		if time.Now().After(q.Expires) {
			return nil, ErrStale
		}
		ctxn, err := g.public(ctx, tx, r, text)
		if err != nil {
			return nil, err
		}
		in.Context = ctxn
		in.Question = text
		r.Job.Expected.Snapshot = uint64(head)
		ids := make([]string, 0, len(ctxn.Evidence))
		for _, s := range ctxn.Evidence {
			ids = append(ids, s.ID)
		}
		if err = g.register(ctx, tx, r, ids); err != nil {
			return nil, err
		}
	case bus.NPC:
		ctxn, err := g.public(ctx, tx, r, r.Meta.Country)
		if err != nil {
			return nil, err
		}
		in.Context = ctxn
		in.Country = r.Meta.Country
		in.Profile = g.profile(r.Meta.Country)
		in.Evidence = ctxn.Evidence
		in.State = ctxn.State
		r.Job.Expected.Snapshot = uint64(head)
		ids := make([]string, 0, len(ctxn.Evidence))
		for _, s := range ctxn.Evidence {
			ids = append(ids, s.ID)
		}
		if err = g.register(ctx, tx, r, ids); err != nil {
			return nil, err
		}
	case bus.Battle:
		round, err := g.battleInput(ctx, tx, r)
		if err != nil {
			return nil, err
		}
		in.Round = round
		ctxn, err := g.public(ctx, tx, r, "")
		if err != nil {
			return nil, err
		}
		// The public context now carries the merged entities and the country
		// catalog; replacing the seed context must not drop them.
		countries := in.Context.Countries
		in.Context = ctxn
		if in.Context.Countries == nil {
			in.Context.Countries = countries
		}
		in.Evidence = ctxn.Evidence
		var refs []string
		for _, group := range [][]domain.Source{round.A, round.B, round.Overrides, round.Unknown} {
			for _, src := range group {
				refs = append(refs, src.ID)
			}
		}
		if err := g.register(ctx, tx, r, refs); err != nil {
			return nil, err
		}
	default:
		return nil, ErrInvalid
	}
	if r.Job.Kind != bus.Extract {
		var refs []string
		for _, f := range in.State {
			if f.Ref != "" {
				refs = append(refs, f.Ref)
			}
		}
		for _, p := range in.Places {
			refs = append(refs, p.ID)
		}
		for _, src := range in.Evidence {
			refs = append(refs, src.ID)
		}
		if err := g.register(ctx, tx, r, refs); err != nil {
			return nil, err
		}
	}
	return json.Marshal(in)
}

// profile returns the behavior profile of a country: the scenario text for
// seeded codes, a conservative fallback naming the country for dynamic ones.
// The fallback invents no facts — the model works from the public event
// context under the country's title.
func (g *Game) profile(code string) string {
	for _, c := range g.Scenario.Countries {
		if c.Code == code {
			return c.Profile
		}
	}
	title := g.dynamicTitle(code)
	if title == "" {
		return ""
	}
	return "Ты ведёшь страну " + title + ". Опирайся только на известные события " +
		"и сведения из контекста; ничего не выдумывай. Действуй в её интересах " +
		"сдержанно и по существу."
}

// dynamicTitle returns the display title of a host-created country, empty
// for scenario seeds.
func (g *Game) dynamicTitle(code string) string {
	var title string
	err := g.transaction(context.Background(), func(tx pgx.Tx) error {
		rows, err := g.repo.ListTitles(context.Background(), tx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.Code == code {
				title = r.Title
			}
		}
		return nil
	})
	if err != nil {
		return ""
	}
	return title
}

func (g *Game) check(ctx context.Context, tx pgx.Tx, r *Run) error {
	c, err := g.repo.Counters(ctx, tx)
	if err != nil {
		return err
	}
	head, gen, ready, access, config := c.Head, c.Generation, c.Ready, c.Access, c.Config
	switch r.Job.Kind {
	case bus.Extract:
		if r.Generation != gen {
			return ErrStale
		}
		if int64(r.Job.Expected.Snapshot) > ready {
			return ErrPending
		}
	case bus.Answer:
		if ready != head {
			return ErrPending
		}
		if int64(r.Job.Expected.Snapshot) != head {
			return ErrStale
		}
	case bus.NPC:
		if ready != head {
			return ErrPending
		}
		if int64(r.Job.Expected.Snapshot) != head || int64(r.Job.Expected.AccessRevision) != access || int64(r.Job.Expected.ConfigRevision) != config {
			return ErrStale
		}
		state, err := g.repo.NPCCountryState(ctx, tx, r.Meta.Country, false)
		if err != nil || state.Player != nil || !state.Active || !state.NPCEnabled {
			return ErrStale
		}
	case bus.Battle:
		// The calculation validates against the immutable snapshot the job
		// carries (frozen revisions in the database), never against the
		// live head: publications that arrive mid-calculation belong to the
		// next calculation. Only the battle's lifecycle status matters —
		// the round must still be open (or a legacy frozen one).
		_, _, status, err := g.repo.BattleVersionStatus(ctx, tx, r.Meta.Thread, r.Meta.Round)
		if err != nil {
			return ErrStale
		}
		if status != "open" && status != "frozen" {
			return ErrStale
		}
		if ok, err := g.repo.FrozenExists(ctx, tx, r.Job.InputId); err != nil || !ok {
			return ErrStale
		}
		// The revocation and the config revisions are re-checked against the
		// live counters: a revoked host loses the draft. The snapshot itself
		// is never compared with the live head — the pinned snapshot survives
		// a later edit, re-side or head change.
		if int64(r.Job.Expected.AccessRevision) != access || int64(r.Job.Expected.ConfigRevision) != config {
			return ErrStale
		}
		// The world snapshot must exist at the pinned seq. A missing one
		// with the head still at the expectation is the legacy pending
		// state: the projection has not caught up yet, wait. A head past
		// the expectation means the seq was skipped — the snapshot will
		// never appear, the attempt is stale. An existing snapshot never
		// waits for the head.
		if ok, err := g.repo.WorldSnapshotExists(ctx, tx, int64(r.Job.Expected.Snapshot)); err != nil {
			return ErrStale
		} else if ok {
			return nil
		} else if head == int64(r.Job.Expected.Snapshot) {
			return ErrPending
		}
		return ErrStale
	}
	return nil
}

func (g *Game) reserve(ctx context.Context, tx pgx.Tx, r *Run, d *pb.Deliver) (func() pb.Code, error) {
	if r.Job.Kind == bus.Answer {
		allowed, err := g.allowed(ctx, tx, r)
		if err != nil {
			return nil, err
		}
		if _, err := domain.CheckAnswer(d.GetAnswerJson(), allowed); err != nil {
			return nil, ErrInvalid
		}
		chat, thread, err := g.repo.QuestionTarget(ctx, tx, r.Job.InputId)
		if err != nil {
			return nil, ErrStale
		}
		if err := g.repo.InsertPreparedDelivery(ctx, tx, r.Job.JobId, "answer"); err != nil {
			return nil, err
		}
		return func() pb.Code { return g.sendAnswer(chat, thread, r, d.GetAnswerJson()) }, nil
	}
	allowed, err := g.allowed(ctx, tx, r)
	if err != nil {
		return nil, err
	}
	round, err := g.battleInput(ctx, tx, r)
	if err != nil {
		return nil, ErrStale
	}
	// The world context is pinned to the snapshot the calculation was
	// made for, not to the latest one: a snapshot materialized after the
	// job was enqueued never leaks into this preparation.
	raw, err := g.repo.SnapshotFacts(ctx, tx, int64(r.Job.Expected.Snapshot))
	if err != nil {
		return nil, err
	}
	var world domain.World
	if err := json.Unmarshal(raw, &world); err != nil {
		return nil, err
	}
	assets := map[string]string{}
	control := map[string]string{}
	// Host-created countries participate in battle validation the same way
	// as scenario seeds. The explicit catalog is the country_title codes,
	// and the merge keeps the scenario aliases beside the catalog ones.
	battleEntities := g.Scenario.Entities
	var battleCountries []string
	if dyn, derr := g.dynamicEntitiesTx(ctx, tx); derr == nil && dyn != nil {
		battleEntities, battleCountries = domain.MergeEntities(g.Scenario.Entities, dyn)
	}
	for _, f := range world.At(r.Meta.Day) {
		if f.Key == "state" || f.Key == "status" {
			assets[f.Subject] = f.Value
		}
		if f.Key == "control" {
			control[f.Subject] = f.Value
		}
	}
	if _, err := domain.CheckBattle(d.GetBattleJson(), round.Pools, allowed, assets, control, battleEntities, domain.CountrySet(battleCountries)); err != nil {
		return nil, ErrInvalid
	}
	// The accepted draft is stored here, in the same transaction: the wars
	// detail shows exactly this validated result for the snapshot, never a
	// raw provider answer of an earlier attempt. The draft stays private.
	if err := g.repo.StoreBattleDraft(ctx, tx, r.Job.InputId, d.GetBattleJson()); err != nil {
		return nil, err
	}
	// Confidential result: the initiating host gets the draft. The
	// initiator is pinned inside the snapshot the job carries; legacy rows
	// (no initiator recorded) keep the shared admin_dm fallback. A revoked
	// host (not trusted at startup) must never receive another host's draft:
	// the attempt goes stale instead of being delivered.
	dm, err := g.repo.FrozenInitiator(ctx, tx, r.Job.InputId)
	if err != nil {
		return nil, ErrStale
	}
	if dm == 0 {
		// Legacy snapshot: the initiator recorded on the battle round; a
		// round without any keeps the shared admin_dm fallback.
		if dm, err = g.repo.BattleInitiator(ctx, tx, r.Meta.Thread, r.Meta.Round); err != nil {
			return nil, ErrStale
		}
	}
	if dm == 0 {
		if dm, err = g.repo.AdminDM(ctx, tx); err != nil || dm == 0 {
			return nil, ErrStale
		}
	}
	// A revoked host (not trusted at startup) never receives another host's
	// draft: the attempt goes stale instead of being delivered.
	if !g.IsAdmin(dm) {
		return nil, ErrStale
	}
	if err := g.repo.InsertPreparedDelivery(ctx, tx, r.Job.JobId, "dm"); err != nil {
		return nil, err
	}
	// The unified decision text names the sides by their real catalog
	// names; the catalog is the same merged one the validation used.
	nameA, nameB := entityTitle(battleEntities, round.PartyA), entityTitle(battleEntities, round.PartyB)
	return func() pb.Code { return g.sendBattle(dm, r, d.GetBattleJson(), nameA, nameB) }, nil
}

func (g *Game) sendAnswer(chat, thread int64, r *Run, raw []byte) pb.Code {
	text, code := g.formatAnswer(raw)
	if code != bus.OK {
		return code
	}
	return g.sendParts(chat, thread, 0, r, text, "answer")
}

func (g *Game) sendBattle(dm int64, r *Run, raw []byte, nameA, nameB string) pb.Code {
	text, code := g.formatBattle(raw, nameA, nameB)
	if code != bus.OK {
		return code
	}
	return g.sendParts(dm, 0, 0, r, text, "dm")
}

func (g *Game) sendParts(chat, thread, reply int64, r *Run, text, mode string) pb.Code {
	var ids []int64
	for i, part := range telegram.Split(text) {
		sendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		msg, err := g.Messenger.Send(sendCtx, telegram.Out{Chat: chat, Thread: thread, Reply: reply, Text: part})
		cancel()
		if err != nil {
			if errors.Is(err, telegram.ErrRejected) {
				g.finishDelivery(r, "failed", ids)
				return bus.Rejected
			}
			g.finishDelivery(r, "unknown", ids)
			return bus.Unknown
		}
		ids = append(ids, msg.ID)
		reply = 0
		_ = i
	}
	g.finishDelivery(r, "sent", ids)
	return bus.Done
}

func (g *Game) finishDelivery(r *Run, status string, ids []int64) {
	mode := "dm"
	switch r.Job.Kind {
	case bus.NPC:
		mode = "npc"
	case bus.Answer:
		mode = "answer"
	}
	metrics.Deliveries.WithLabelValues(mode, status).Inc()
	audit.Delivery(r.Job.JobId, mode, status, len(ids), ids)
	switch status {
	case "unknown":
		metrics.Error("delivery", "unknown_delivery")
	case "failed":
		metrics.Error("delivery", "rejected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	jobStatus := "done"
	if status == "unknown" {
		jobStatus = "unknown"
	}
	if status == "failed" {
		jobStatus = "failed"
	}
	_ = pgx.BeginFunc(ctx, g.DB, func(tx pgx.Tx) error {
		if err := g.repo.FinishDelivery(ctx, tx, r.Job.JobId, status, jobStatus, ids); err != nil {
			return err
		}
		if r.Job.Kind == bus.Answer {
			if age, e := g.repo.QuestionAge(ctx, tx, r.Job.InputId); e == nil {
				metrics.QuestionLatency.Observe(age)
			}
			metrics.Questions.WithLabelValues("answered").Inc()
			return g.repo.DeleteQuestionInput(ctx, tx, r.Job.InputId)
		}
		return nil
	})
}

func (g *Game) formatAnswer(raw []byte) (string, pb.Code) {
	var v struct {
		Status string   `json:"status"`
		Text   string   `json:"text"`
		Refs   []string `json:"refs"`
	}
	if json.Unmarshal(raw, &v) != nil || domain.Validate("answer", raw) != nil {
		return "", bus.Rejected
	}
	return menus.Text("answer", menus.Data{"Text": v.Text, "Refs": v.Refs, "Status": v.Status}), bus.OK
}

// formatBattle validates the accepted draft and renders the unified
// decision text: the exact header, the outcome by the pinned sides' real
// catalog names and the short explanation. The full draft stays in the
// journal untouched.
func (g *Game) formatBattle(raw []byte, nameA, nameB string) (string, pb.Code) {
	var v domain.Battle
	if domain.Validate("battle", raw) != nil || json.Unmarshal(raw, &v) != nil {
		return "", bus.Rejected
	}
	return menus.Text("battle", menus.Data{"Text": VerdictText(v.Outcome, nameA, nameB, v.Summary)}), bus.OK
}
