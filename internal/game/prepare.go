package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
)

type Messenger interface {
	Send(context.Context, telegram.Out) (telegram.Message, error)
	React(context.Context, int64, int64, string) error
	Ack(context.Context, string) error
}

func (g *Game) notify(code, reason string) {
	if g.Messenger == nil {
		return
	}
	var dm int64
	if err := g.DB.QueryRow(context.Background(), `select coalesce(admin_dm,0) from game where id=1`).Scan(&dm); err != nil || dm == 0 {
		return
	}
	name := "alert_failed"
	if code == "stale" {
		name = "alert_stale"
	}
	_, _ = g.Messenger.Send(context.Background(), telegram.Out{Chat: dm, Text: menus.Text(name, menus.Data{"Reason": reason})})
}

func (g *Game) mark(msg int64, partial bool) {
	if g.Messenger == nil {
		return
	}
	var chat, thread int64
	if err := g.DB.QueryRow(context.Background(), `select tg_chat,events_thread from game where id=1`).Scan(&chat, &thread); err != nil {
		return
	}
	name := "status_done"
	if partial {
		name = "status_partial"
	}
	if g.allowReaction() {
		_ = g.Messenger.React(context.Background(), chat, msg, "👍")
		return
	}
	_, _ = g.Messenger.Send(context.Background(), telegram.Out{Chat: chat, Thread: thread, Reply: msg, Text: menus.Text(name)})
}

func (g *Game) allowReaction() bool { return g.Reactions }

func (g *Game) prepare(ctx context.Context, tx pgx.Tx, r *Run) ([]byte, error) {
	var head int64
	var day string
	if err := tx.QueryRow(ctx, `select head,game_day::text from game where id=1`).Scan(&head, &day); err != nil {
		return nil, err
	}
	in := domain.Input{Context: domain.Context{Version: g.Scenario.Version, Date: day, Entities: g.Scenario.Entities, Places: g.Scenario.Places, Keys: domain.Keys}}
	switch r.Job.Kind {
	case bus.Extract:
		src, err := source(ctx, tx, r.Meta)
		if err != nil {
			return nil, err
		}
		in.Date, in.Source = src.Date, &src
		var state projection
		if err := tx.QueryRow(ctx, `select state from projection where generation=$1 and position=$2`, r.Generation, r.Meta.Position-1).Scan(&state); err != nil {
			return nil, ErrPending
		}
		in.State = state.World.At(src.Date)
		in.Evidence = []domain.Source{src}
		r.Job.Expected.Snapshot = uint64(r.Meta.Position - 1)
	case bus.Answer:
		var body, chat, thread, user int64
		var text string
		var exp time.Time
		if err := tx.QueryRow(ctx, `select body,chat_id,thread_id,user_id,expires_at from question_input where id=$1`, r.Job.InputId).Scan(&text, &chat, &thread, &user, &exp); err != nil {
			return nil, ErrInvalid
		}
		_ = body
		if time.Now().After(exp) {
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
		in.Context = ctxn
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

func (g *Game) profile(code string) string {
	for _, c := range g.Scenario.Countries {
		if c.Code == code {
			return c.Profile
		}
	}
	return ""
}

func (g *Game) check(ctx context.Context, tx pgx.Tx, r *Run) error {
	var head, gen, ready, access, config int64
	var day string
	if err := tx.QueryRow(ctx, `select head,generation,ready,access_revision,config_revision,game_day::text from game where id=1`).Scan(&head, &gen, &ready, &access, &config, &day); err != nil {
		return err
	}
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
		var player *int64
		var active, npcEnabled bool
		var npcOrder *int
		if err := tx.QueryRow(ctx, `select player_id,active,npc_order,npc_enabled from country where game_id=1 and code=$1`, r.Meta.Country).Scan(&player, &active, &npcOrder, &npcEnabled); err != nil || player != nil || !active || npcOrder == nil || !npcEnabled {
			return ErrStale
		}
	case bus.Battle:
		var ver, cutoff int64
		var status string
		if err := tx.QueryRow(ctx, `select version,coalesce(cutoff,0),status from battle where game_id=1 and thread_id=$1 and round_no=$2`, r.Meta.Thread, r.Meta.Round).Scan(&ver, &cutoff, &status); err != nil {
			return ErrStale
		}
		if ready != head {
			return ErrPending
		}
		if status != "frozen" || cutoff != r.Meta.Position || int64(r.Job.Expected.AccessRevision) != access || int64(r.Job.Expected.ConfigRevision) != config || int64(r.Job.Expected.Snapshot) != head {
			return ErrStale
		}
	}
	return nil
}

func (g *Game) preparePost(ctx context.Context, tx pgx.Tx, r *Run, p *pb.PublicPost) error {
	allowed, err := g.allowed(ctx, tx, r)
	if err != nil {
		return err
	}
	if !allowed.Check(p.Refs) || len(p.Text) == 0 || len(p.Text) > 1200 || p.Thread == "" || p.Action == "" || p.Kind == "" {
		return ErrInvalid
	}
	tag, err := tx.Exec(ctx, `update npc_slot set status='prepared' where game_id=1 and job_id=$1 and status in ('waiting','prepared','active')`, r.Job.JobId)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStale
	}
	_, err = tx.Exec(ctx, `insert into delivery(job_id,mode,status,public_text) values($1,'npc','prepared',$2)
		on conflict(job_id) do update set status='prepared',public_text=excluded.public_text`, r.Job.JobId, p.Text)
	return err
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
		var chat, thread int64
		if err := tx.QueryRow(ctx, `select chat_id,coalesce(thread_id,0) from question_input where id=$1`, r.Job.InputId).Scan(&chat, &thread); err != nil {
			return nil, ErrStale
		}
		if _, err := tx.Exec(ctx, `insert into delivery(job_id,mode,status,public_text,started_at) values($1,'answer','prepared',null,now())
			on conflict(job_id) do nothing`, r.Job.JobId); err != nil {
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
	var world domain.World
	if err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 order by seq desc limit 1`).Scan(&world); err != nil {
		return nil, err
	}
	assets := map[string]string{}
	control := map[string]string{}
	for _, f := range world.At(r.Meta.Day) {
		if f.Key == "state" || f.Key == "status" {
			assets[f.Subject] = f.Value
		}
		if f.Key == "control" {
			control[f.Subject] = f.Value
		}
	}
	if _, err := domain.CheckBattle(d.GetBattleJson(), round.Pools, allowed, assets, control); err != nil {
		return nil, ErrInvalid
	}
	var dm int64
	if err := tx.QueryRow(ctx, `select coalesce(admin_dm,0) from game where id=1`).Scan(&dm); err != nil || dm == 0 {
		return nil, ErrStale
	}
	if _, err := tx.Exec(ctx, `insert into delivery(job_id,mode,status,public_text,started_at) values($1,'dm','prepared',null,now())
		on conflict(job_id) do nothing`, r.Job.JobId); err != nil {
		return nil, err
	}
	return func() pb.Code { return g.sendBattle(dm, r, d.GetBattleJson()) }, nil
}

func (g *Game) sendAnswer(chat, thread int64, r *Run, raw []byte) pb.Code {
	text, code := g.formatAnswer(raw)
	if code != bus.OK {
		return code
	}
	return g.sendParts(chat, thread, 0, r, text, "answer")
}

func (g *Game) sendBattle(dm int64, r *Run, raw []byte) pb.Code {
	text, code := g.formatBattle(raw)
	if code != bus.OK {
		return code
	}
	return g.sendParts(dm, 0, 0, r, text, "dm")
}

func (g *Game) sendParts(chat, thread, reply int64, r *Run, text, mode string) pb.Code {
	var ids []int64
	for i, part := range telegram.Split(text) {
		msg, err := g.Messenger.Send(context.Background(), telegram.Out{Chat: chat, Thread: thread, Reply: reply, Text: part})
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
		if _, err := tx.Exec(ctx, `update delivery set status=$2,tg_msg_ids=coalesce($3::bigint[],'{}'),sent_at=now() where job_id=$1`, r.Job.JobId, status, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update job set status=$2,updated_at=now() where id=$1`, r.Job.JobId, jobStatus); err != nil {
			return err
		}
		if r.Job.Kind == bus.Answer {
			var age float64
			if e := tx.QueryRow(ctx, `select coalesce(extract(epoch from now()-created_at),0)::float8 from question_input where id=$1`, r.Job.InputId).Scan(&age); e == nil {
				metrics.QuestionLatency.Observe(age)
			}
			metrics.Questions.WithLabelValues("answered").Inc()
			_, err := tx.Exec(ctx, `delete from question_input where id=$1`, r.Job.InputId)
			return err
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

func (g *Game) formatBattle(raw []byte) (string, pb.Code) {
	var v domain.Battle
	if domain.Validate("battle", raw) != nil || json.Unmarshal(raw, &v) != nil {
		return "", bus.Rejected
	}
	return menus.Text("battle", menus.Data{"Report": v}), bus.OK
}

var _ = fmt.Sprintf
var _ = uuid.New
