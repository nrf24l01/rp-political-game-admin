package game

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres/db"
	"google.golang.org/protobuf/proto"
	"log/slog"
	"time"
)

type Game struct {
	DB        *pgxpool.Pool
	repo      *postgres.Repo
	Bus       *bus.Bus
	Config    Config
	Now       func() time.Time
	Scenario  domain.Scenario
	Messenger Messenger
	Reactions bool
	key       [32]byte
	Hooks
}

// Hooks bind the transactions to domain handlers. A missing handler is fail-closed.
type Hooks struct {
	Prepare func(context.Context, pgx.Tx, *Run) ([]byte, error)
	Read    func(context.Context, pgx.Tx, *Run, *pb.Read) ([]byte, error)
	Apply   func(context.Context, pgx.Tx, *Run, *pb.PublicResult) (func(), error)
	Reserve func(context.Context, pgx.Tx, *Run, *pb.Deliver) (func() pb.Code, error)
	Current func(context.Context, pgx.Tx, *Run) error
	Notify  func(string, string)
}

// New wires the game service. A failure to seed the HMAC key stops startup
// instead of silently producing a predictable grant.
func New(p *pgxpool.Pool, b *bus.Bus, c Config) (*Game, error) {
	g := &Game{DB: p, repo: postgres.NewRepo(p), Bus: b, Config: c, Now: time.Now}
	if _, err := rand.Read(g.key[:]); err != nil {
		return nil, fmt.Errorf("hmac_seed: %w", err)
	}
	return g, nil
}

type Meta struct {
	Msg, Rev, Position, Target, Thread, Round, Battle int64
	Day, Country                                      string
}
type Run struct {
	Job                *pb.Job
	Meta               Meta
	Generation         int64
	Attempt, Status    string
	Sequence, Delivery uint64
	Failures           int
}

var (
	ErrStale   = errors.New("stale_version")
	ErrPending = errors.New("projection_pending")
	ErrInvalid = errors.New("invalid_input")
)

func enqueue(ctx context.Context, tx pgx.Tx, k pb.Kind, dedup string, generation int64, v *pb.Versions, meta Meta, expires time.Time) (*pb.Job, error) {
	return enqueueWithInput(ctx, tx, k, dedup, "", generation, v, meta, expires)
}

func enqueueWithInput(ctx context.Context, tx pgx.Tx, k pb.Kind, dedup, inputID string, generation int64, v *pb.Versions, meta Meta, expires time.Time) (*pb.Job, error) {
	if inputID == "" {
		inputID = uuid.NewString()
	}
	j := &pb.Job{JobId: uuid.NewString(), InputId: inputID, GameId: "1", Kind: k, Expected: v, ExpiresAtUnixMs: expires.UnixMilli(), BundleVersion: bus.Bundle}
	data, err := proto.Marshal(j)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `insert into job(id,game_id,kind,dedup,input_id,expected,status,bundle_version,expires_at,generation,meta,wire)
 values($1,1,$2,$3,$4,$5,'pending',$6,$7,$8,$9,$10)`, j.JobId, bus.Name[k], dedup, j.InputId, v, bus.Bundle, expires, generation, meta, data)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `insert into bus_outbox(event_id,job_id,subject) values($1,$2,$3)`, uuid.NewString(), j.JobId, bus.JobSubject[k])
	if err == nil {
		metrics.JobsEnqueued.WithLabelValues(bus.Name[k]).Inc()
	}
	return j, err
}
func kindOfSubject(subject string) string {
	for kind, s := range bus.JobSubject {
		if s == subject {
			return bus.Name[kind]
		}
	}
	return "unknown"
}

func (g *Game) PublishOutbox(ctx context.Context) error {
	q := db.New(g.DB)
	rows, err := q.Outgoing(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err = g.Bus.Publish(ctx, bus.Jobs, row.Subject, row.Event, row.Wire); err != nil {
			metrics.OutboxPublishFailures.WithLabelValues(kindOfSubject(row.Subject)).Inc()
			metrics.Error("nats", "publish")
			audit.Outbox(row.Event, "", row.Subject, kindOfSubject(row.Subject), "deferred", 0)
			slog.Warn("publish_deferred", "event", row.Event)
			if err = q.Deferred(ctx, row.Event); err != nil {
				return err
			}
			break
		}
		audit.Outbox(row.Event, "", row.Subject, kindOfSubject(row.Subject), "published", 0)
		if err = q.Published(ctx, row.Event); err != nil {
			return err
		}
	}
	return nil
}

// Lock order everywhere: game, job, then the domain rows. Never call Telegram inside.
func (g *Game) transaction(ctx context.Context, fn func(pgx.Tx) error) error {
	return g.repo.InTx(ctx, fn)
}
func load(ctx context.Context, tx pgx.Tx, id string) (*Run, error) {
	r := &Run{Job: new(pb.Job)}
	var wire []byte
	err := tx.QueryRow(ctx, `select wire,meta,generation,status,coalesce(current_attempt::text,''),last_sequence,last_delivery,failures from job where id=$1 for update`, id).Scan(&wire, &r.Meta, &r.Generation, &r.Status, &r.Attempt, &r.Sequence, &r.Delivery, &r.Failures)
	if err != nil {
		return nil, err
	}
	return r, proto.Unmarshal(wire, r.Job)
}
func (r *Run) code() pb.Code {
	switch r.Status {
	case "accepted", "done":
		return bus.Done
	case "unknown":
		return bus.Unknown
	case "sending":
		return bus.InFlight
	case "failed", "missed":
		return bus.Rejected
	case "superseded":
		return bus.Stale
	}
	return bus.OK
}
func (g *Game) grant(r *Run) []byte {
	mac := hmac.New(sha256.New, g.key[:])
	_, _ = fmt.Fprint(mac, r.Job.JobId, r.Attempt)
	return mac.Sum(nil)
}
func (g *Game) current(ctx context.Context, tx pgx.Tx, r *Run) error {
	if time.Now().UnixMilli() >= r.Job.ExpiresAtUnixMs {
		return ErrStale
	}
	if g.Current != nil {
		return g.Current(ctx, tx, r)
	}
	return nil
}
func transition(ctx context.Context, tx pgx.Tx, r *Run, status, reason string) error {
	audit.Job(r.Job.JobId, bus.Name[r.Job.Kind], status, reason, r.Attempt, r.Job.InputId, int(r.Generation), r.Failures,
		r.Job.Expected.GetSnapshot(), r.Job.Expected.GetAccessRevision(), r.Job.Expected.GetConfigRevision(), r.Job.Expected.GetInputRevision())
	if status == "failed" || status == "superseded" {
		metrics.JobsTerminal.WithLabelValues(bus.Name[r.Job.Kind], status, reason).Inc()
	}
	_, err := tx.Exec(ctx, `update job set status=$2,error_code=nullif($3,''),updated_at=now() where id=$1`, r.Job.JobId, status, reason)
	if err == nil && r.Job.Kind == bus.Answer && (status == "done" || status == "failed" || status == "superseded" || status == "unknown") {
		_, err = tx.Exec(ctx, `delete from question_input where id=$1`, r.Job.InputId)
	}
	return err
}
func (g *Game) cancel(ctx context.Context, tx pgx.Tx, r *Run, reason error) (pb.Code, error) {
	if errors.Is(reason, ErrStale) {
		return bus.Stale, transition(ctx, tx, r, "superseded", "stale")
	}
	if errors.Is(reason, ErrInvalid) {
		return bus.Rejected, transition(ctx, tx, r, "failed", "invalid")
	}
	return bus.Retry, reason
}
func (g *Game) start(ctx context.Context, in *pb.Begin) *pb.ContextReply {
	out := &pb.ContextReply{Code: bus.Retry}
	var alert string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		r, err := load(ctx, tx, in.JobId)
		if errors.Is(err, pgx.ErrNoRows) {
			out.Code = bus.Rejected
			return nil
		}
		if err != nil {
			return err
		}
		if !proto.Equal(r.Job, in.Job) {
			out.Code = bus.Rejected
			return nil
		}
		if c := r.code(); c != bus.OK {
			out.Code = c
			return nil
		}
		if in.StreamSequence < r.Sequence || in.StreamSequence == r.Sequence && (in.DeliveryNo < r.Delivery || in.DeliveryNo == r.Delivery && in.AttemptId != r.Attempt) {
			out.Code = bus.Stale
			return nil
		}
		if err = g.current(ctx, tx, r); err != nil {
			if r.Job.Kind == bus.Battle && errors.Is(err, ErrStale) {
				alert = "stale"
			}
			out.Code, err = g.cancel(ctx, tx, r, err)
			return err
		}
		if g.Prepare == nil {
			return ErrPending
		}
		r.Attempt = in.AttemptId
		input, err := g.Prepare(ctx, tx, r)
		if err != nil {
			if errors.Is(err, ErrPending) {
				return err
			}
			out.Code, err = g.cancel(ctx, tx, r, err)
			if err == nil && r.Job.Kind == bus.NPC {
				_, _ = tx.Exec(ctx, `update npc_slot set status='waiting',job_id=null where job_id=$1 and due_at>now()`, r.Job.JobId)
			}
			return err
		}
		if len(input) > bus.MaxPayload-1024 {
			alert = "failed"
			out.Code, err = g.cancel(ctx, tx, r, ErrInvalid)
			return err
		}
		_, err = tx.Exec(ctx, `update job set status='active',current_attempt=$2,last_stream=$3,last_sequence=$4,last_delivery=$5,updated_at=now() where id=$1`, in.JobId, r.Attempt, in.StreamName, in.StreamSequence, in.DeliveryNo)
		audit.Job(r.Job.JobId, bus.Name[r.Job.Kind], "active", "", r.Attempt, r.Job.InputId, int(r.Generation), r.Failures,
			r.Job.Expected.GetSnapshot(), r.Job.Expected.GetAccessRevision(), r.Job.Expected.GetConfigRevision(), r.Job.Expected.GetInputRevision())
		out = &pb.ContextReply{Code: bus.OK, Scope: &pb.Scope{JobId: in.JobId, AttemptId: r.Attempt, Grant: g.grant(r)}, Bound: r.Job.Expected, InputJson: input, ExpiresAtUnixMs: r.Job.ExpiresAtUnixMs}
		return err
	})
	if err != nil {
		metrics.Error("job", "internal")
		slog.Warn("begin_failed", "kind", int32(in.Job.Kind))
		return &pb.ContextReply{Code: bus.Retry}
	}
	if alert != "" && g.Notify != nil {
		g.Notify(alert, "stale_version")
	}
	return out
}
func (g *Game) scoped(ctx context.Context, tx pgx.Tx, s *pb.Scope) (*Run, error) {
	r, err := load(ctx, tx, s.JobId)
	if err != nil {
		return nil, err
	}
	if r.Status != "active" || r.Attempt != s.AttemptId || !hmac.Equal(g.grant(r), s.Grant) {
		return nil, ErrStale
	}
	return r, g.current(ctx, tx, r)
}
func (g *Game) read(ctx context.Context, q *pb.Read) *pb.ReadReply {
	out := &pb.ReadReply{Code: bus.Rejected}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		r, err := g.scoped(ctx, tx, q.Scope)
		if err != nil {
			return err
		}
		if g.Read == nil || r.Job.Kind == bus.Extract || r.Job.Kind != bus.NPC && (q.GetRestrictions() != nil || q.GetPlans() != nil) {
			return ErrInvalid
		}
		out.PageJson, err = g.Read(ctx, tx, r, q)
		if err != nil {
			return err
		}
		if len(out.PageJson) > bus.MaxPayload-1024 {
			return ErrInvalid
		}
		out.Code = bus.OK
		out.Snapshot = r.Job.Expected.Snapshot
		return nil
	})
	if errors.Is(err, ErrStale) {
		return &pb.ReadReply{Code: bus.Stale}
	}
	if err != nil {
		return &pb.ReadReply{Code: bus.Rejected}
	}
	return out
}
