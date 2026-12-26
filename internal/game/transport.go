package game

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"google.golang.org/protobuf/proto"
	"log/slog"
	"strings"
	"time"
)

func (g *Game) receipt(ctx context.Context, id, attempt, reason string, d *pb.Deliver) *pb.Receipt {
	out := &pb.Receipt{JobId: id, AttemptId: attempt, Code: bus.Stale}
	var send func() pb.Code
	var alert string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		r, err := load(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.Attempt != attempt {
			return nil
		}
		out.Code = r.code()
		if out.Code != bus.OK {
			return nil
		}
		if reason != "" {
			if r.Status != "active" {
				out.Code = bus.Retry
				return nil
			}
			if reason == "provider" && r.Failures < 4 {
				out.Code = bus.Retry
				_, err = tx.Exec(ctx, `update job set failures=failures+1,status='pending',updated_at=now() where id=$1`, id)
				return err
			}
			metrics.Error("job", reason)
			alert = "failed"
			if reason == "stale" {
				alert = "stale"
				out.Code = bus.Stale
				return transition(ctx, tx, r, "superseded", reason)
			}
			out.Code = bus.Rejected
			if r.Job.Kind == bus.NPC {
				slotStatus := "failed"
				if reason == "skip" {
					slotStatus = "skipped"
				}
				_, _ = tx.Exec(ctx, `update npc_slot set status=$2 where job_id=$1 and status in ('waiting','prepared','active','sending','unknown')`, id, slotStatus)
			}
			return transition(ctx, tx, r, "failed", reason)
		}
		if d == nil {
			if r.Status == "pending" {
				out.Code = bus.Retry
			}
			return nil
		}
		if !proto.Equal(r.Job.Expected, d.Bound) || g.Reserve == nil || !deliverable(r.Job.Kind, d) {
			out.Code = bus.Rejected
			return nil
		}
		checked, err := g.scoped(ctx, tx, d.Scope)
		if checked == nil {
			out.Code = bus.Stale
			return nil
		}
		if err == nil {
			send, err = g.Reserve(ctx, tx, r, d)
		}
		if err != nil {
			send = nil
			if r.Job.Kind == bus.Battle {
				alert = "stale"
				if errors.Is(err, ErrInvalid) {
					alert = "failed"
				}
			}
			out.Code, err = g.cancel(ctx, tx, r, err)
			if err == nil && r.Job.Kind == bus.NPC {
				_, _ = tx.Exec(ctx, `update npc_slot set status='waiting',job_id=null where job_id=$1 and due_at>now()`, id)
			}
			return err
		}
		if r.Job.Kind == bus.Answer || r.Job.Kind == bus.Battle {
			if _, err := tx.Exec(ctx, `update delivery set status='sending',started_at=coalesce(started_at,now()) where job_id=$1 and status='prepared'`, r.Job.JobId); err != nil {
				return err
			}
		}
		return transition(ctx, tx, r, "sending", "")
	})
	if err != nil {
		out.Code = bus.Retry
		return out
	}
	if send != nil {
		out.Code = send()
	}
	if alert != "" && g.Notify != nil {
		g.Notify(alert, reason)
	}
	return out
}
func (g *Game) handle(ctx context.Context, m *nats.Msg) {
	if !strings.HasPrefix(m.Reply, "_INBOX.engine.") {
		return
	}
	var in, out proto.Message
	switch m.Subject {
	case bus.Begin:
		in = new(pb.Begin)
	case bus.Fail:
		in = new(pb.Fail)
	case bus.Status:
		in = new(pb.Status)
	case bus.DeliverAnswer, bus.DeliverBattle:
		in = new(pb.Deliver)
	default:
		in = new(pb.Read)
	}
	if bus.Decode(m.Subject, m.Data, in) != nil {
		_ = m.Respond(nil)
		return
	}
	switch v := in.(type) {
	case *pb.Begin:
		out = g.start(ctx, v)
	case *pb.Read:
		out = g.read(ctx, v)
	case *pb.Status:
		out = g.receipt(ctx, v.JobId, v.AttemptId, "", nil)
	case *pb.Fail:
		out = g.receipt(ctx, v.JobId, v.AttemptId, v.ReasonCode, nil)
	case *pb.Deliver:
		out = g.receipt(ctx, v.Scope.JobId, v.Scope.AttemptId, "", v)
	}
	data, err := proto.Marshal(out)
	if err != nil || m.Respond(data) != nil {
		metrics.Error("nats", "publish")
		slog.Warn("core_reply_failed")
	}
}
func (g *Game) accept(ctx context.Context, v *pb.PublicResult) error {
	var after func()
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `insert into result_inbox(result_id,job_id,attempt_id,disposition) values($1,$2,$3,'superseded') on conflict do nothing`, v.ResultId, v.JobId, v.AttemptId)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		r, err := load(ctx, tx, v.JobId)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.Status != "active" || r.Attempt != v.AttemptId || !proto.Equal(r.Job.Expected, v.Bound) || !publicResult(r.Job.Kind, v) {
			return nil
		}
		if g.Apply == nil {
			return ErrPending
		}
		if err = g.current(ctx, tx, r); err == nil {
			// A bad result must roll back all partial projection writes, but keep the inbox disposition.
			err = pgx.BeginFunc(ctx, tx, func(child pgx.Tx) error {
				var e error
				after, e = g.Apply(ctx, child, r, v)
				return e
			})
		}
		if err != nil {
			after = nil
			if errors.Is(err, ErrInvalid) && g.Notify != nil {
				after = func() { g.Notify("failed", "invalid") }
			}
			_, err = g.cancel(ctx, tx, r, err)
			return err
		}
		if err = transition(ctx, tx, r, "accepted", ""); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update result_inbox set disposition='accepted' where result_id=$1`, v.ResultId)
		return err
	})
	if err == nil && after != nil {
		after()
	}
	return err
}
func (g *Game) result(ctx context.Context, m js.Msg) {
	var v pb.PublicResult
	if err := bus.Decode(m.Subject(), m.Data(), &v); err != nil {
		metrics.Error("protocol", "invalid_job")
		slog.Warn("bad_result")
		_ = m.Term()
		return
	}
	if err := g.accept(ctx, &v); err != nil {
		metrics.Error("db", "unavailable")
		slog.Warn("result_deferred", "job", v.JobId)
		_ = m.NakWithDelay(2 * time.Second)
		return
	}
	if err := m.Ack(); err != nil {
		metrics.Error("nats", "publish")
		slog.Warn("ack_failed")
	}
}
func (g *Game) Serve(ctx context.Context) error {
	for _, subject := range bus.Core {
		sub, err := g.Bus.NC.Subscribe(subject, func(m *nats.Msg) {
			c, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			g.handle(c, m)
		})
		if err != nil {
			return err
		}
		defer func() { _ = sub.Unsubscribe() }()
	}
	for _, c := range g.Bus.Consumers {
		cc, err := c.Consume(func(m js.Msg) { g.result(ctx, m) }, js.PullMaxMessages(1))
		if err != nil {
			return err
		}
		defer func() { cc.Stop(); <-cc.Closed() }()
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if err := g.PublishOutbox(ctx); err != nil {
				metrics.Error("db", "internal")
				slog.Warn("outbox_failed")
			}
		}
	}
}

func deliverable(kind pb.Kind, d *pb.Deliver) bool {
	return kind == bus.Answer && d.GetAnswerJson() != nil || kind == bus.Battle && d.GetBattleJson() != nil
}

func publicResult(kind pb.Kind, v *pb.PublicResult) bool {
	return kind == bus.NPC && v.GetNpc() != nil || kind == bus.Extract && v.GetExtraction() != nil
}
