// Package jobs owns the job state machine, the outbox publisher and the Core
// NATS transport. It contains no game rules: Prepare, Apply, Read, Reserve and
// Current are explicit dependencies supplied by the game composition root.
package jobs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"google.golang.org/protobuf/proto"
)

// Deps are mandatory dependencies of the state machine. Missing functions make
// startup fail instead of silently skipping a workflow stage.
type Deps struct {
	Repo    *postgres.Repo
	Bus     *bus.Bus
	Now     func() time.Time
	Key     [32]byte
	Prepare func(context.Context, pgx.Tx, *Run) ([]byte, error)
	Read    func(context.Context, pgx.Tx, *Run, *pb.Read) ([]byte, error)
	Apply   func(context.Context, pgx.Tx, *Run, *pb.PublicResult) (func(), error)
	Reserve func(context.Context, pgx.Tx, *Run, *pb.Deliver) (func() pb.Code, error)
	Current func(context.Context, pgx.Tx, *Run) error
	Notify  func(string, string)
}

// Service is the job state machine bound to one game installation.
type Service struct {
	Deps
}

func New(d Deps) (*Service, error) {
	if d.Repo == nil || d.Prepare == nil || d.Read == nil || d.Apply == nil || d.Reserve == nil || d.Current == nil {
		return nil, errors.New("jobs.deps_incomplete")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{Deps: d}, nil
}

type Meta struct {
	Msg, Rev, Position, Target, Thread, Round, Battle int64
	Day, Country                                      string
	// Notify marks the extract of an inbound Telegram event: its successful
	// apply is acknowledged with a 👍 reaction on the original message.
	Notify bool
	// Refs lists the revisions of the contiguous cached tail that follows the
	// queued post: revisions whose stored extraction is replayed through the
	// shared helper right after this job applies, without a model call and
	// without reactions. The last position of the whole batch — the job or its
	// final ref — carries Target and publishes the snapshot.
	Refs []Ref
}

// Ref is one replayed revision of a cached tail.
type Ref struct {
	Msg, Rev int64
	Day      string
	Target   bool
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

func (s *Service) Enqueue(ctx context.Context, tx pgx.Tx, k pb.Kind, dedup string, generation int64, v *pb.Versions, meta Meta, expires time.Time) (*pb.Job, error) {
	return s.EnqueueWithInput(ctx, tx, k, dedup, "", generation, v, meta, expires)
}

func (s *Service) EnqueueWithInput(ctx context.Context, tx pgx.Tx, k pb.Kind, dedup, inputID string, generation int64, v *pb.Versions, meta Meta, expires time.Time) (*pb.Job, error) {
	if inputID == "" {
		inputID = uuid.NewString()
	}
	j := &pb.Job{JobId: uuid.NewString(), InputId: inputID, GameId: "1", Kind: k, Expected: v, ExpiresAtUnixMs: expires.UnixMilli(), BundleVersion: bus.Bundle}
	data, err := proto.Marshal(j)
	if err != nil {
		return nil, err
	}
	expected, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if err := s.Repo.EnqueueJob(ctx, tx, j.JobId, bus.Name[k], dedup, j.InputId, expected, bus.Bundle, expires, generation, metaJSON, data); err != nil {
		return nil, err
	}
	err = s.Repo.EnqueueOutbox(ctx, tx, uuid.NewString(), j.JobId, bus.JobSubject[k])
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

func (s *Service) PublishOutbox(ctx context.Context) error {
	rows, err := s.Repo.OutgoingEvents(ctx, 20)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err = s.Bus.Publish(ctx, bus.Jobs, row.Subject, row.Event, row.Wire); err != nil {
			metrics.OutboxPublishFailures.WithLabelValues(kindOfSubject(row.Subject)).Inc()
			metrics.Error("nats", "publish")
			audit.Outbox(row.Event, "", row.Subject, kindOfSubject(row.Subject), "deferred", 0)
			slog.Warn("publish_deferred", "event", row.Event)
			if err = s.Repo.DeferOutbox(ctx, row.Event); err != nil {
				return err
			}
			break
		}
		audit.Outbox(row.Event, "", row.Subject, kindOfSubject(row.Subject), "published", 0)
		if err = s.Repo.MarkPublished(ctx, row.Event); err != nil {
			return err
		}
	}
	return nil
}

// Lock order everywhere: game, job, then the domain rows. Never call Telegram inside.
func (s *Service) Load(ctx context.Context, tx pgx.Tx, id string) (*Run, error) {
	rec, err := s.Repo.LockJob(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	r := &Run{Job: new(pb.Job), Generation: rec.Generation, Status: rec.Status, Attempt: rec.Attempt,
		Sequence: uint64(rec.Sequence), Delivery: rec.Delivery, Failures: rec.Failures}
	if err := json.Unmarshal(rec.Meta, &r.Meta); err != nil {
		return nil, err
	}
	return r, proto.Unmarshal(rec.Wire, r.Job)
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
func (s *Service) grant(r *Run) []byte {
	mac := hmac.New(sha256.New, s.Key[:])
	_, _ = fmt.Fprint(mac, r.Job.JobId, r.Attempt)
	return mac.Sum(nil)
}
func (s *Service) current(ctx context.Context, tx pgx.Tx, r *Run) error {
	if time.Now().UnixMilli() >= r.Job.ExpiresAtUnixMs {
		return ErrStale
	}
	if s.Current != nil {
		return s.Current(ctx, tx, r)
	}
	return nil
}
func (s *Service) transition(ctx context.Context, tx pgx.Tx, r *Run, status, reason string) error {
	audit.Job(r.Job.JobId, bus.Name[r.Job.Kind], status, reason, r.Attempt, r.Job.InputId, int(r.Generation), r.Failures,
		r.Job.Expected.GetSnapshot(), r.Job.Expected.GetAccessRevision(), r.Job.Expected.GetConfigRevision(), r.Job.Expected.GetInputRevision())
	if status == "failed" || status == "superseded" {
		metrics.JobsTerminal.WithLabelValues(bus.Name[r.Job.Kind], status, reason).Inc()
	}
	if err := s.Repo.SetJobStatus(ctx, tx, r.Job.JobId, status, reason); err != nil {
		return err
	}
	if r.Job.Kind == bus.Answer && (status == "done" || status == "failed" || status == "superseded" || status == "unknown") {
		return s.Repo.DeleteQuestionInput(ctx, tx, r.Job.InputId)
	}
	return nil
}
func (s *Service) cancel(ctx context.Context, tx pgx.Tx, r *Run, reason error) (pb.Code, error) {
	if errors.Is(reason, ErrStale) {
		return bus.Stale, s.transition(ctx, tx, r, "superseded", "stale")
	}
	if errors.Is(reason, ErrInvalid) {
		return bus.Rejected, s.transition(ctx, tx, r, "failed", "invalid")
	}
	return bus.Retry, reason
}
func (s *Service) Begin(ctx context.Context, in *pb.Begin) *pb.ContextReply {
	out := &pb.ContextReply{Code: bus.Retry}
	var alert string
	err := s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		r, err := s.Load(ctx, tx, in.JobId)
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
		if err = s.current(ctx, tx, r); err != nil {
			if r.Job.Kind == bus.Battle && errors.Is(err, ErrStale) {
				alert = "stale"
			}
			out.Code, err = s.cancel(ctx, tx, r, err)
			return err
		}
		if s.Prepare == nil {
			return ErrPending
		}
		r.Attempt = in.AttemptId
		input, err := s.Prepare(ctx, tx, r)
		if err != nil {
			if errors.Is(err, ErrPending) {
				return err
			}
			out.Code, err = s.cancel(ctx, tx, r, err)
			if err == nil && r.Job.Kind == bus.NPC {
				if e := s.Repo.ResetNPCJobSlot(ctx, tx, r.Job.JobId); e != nil {
					return e
				}
			}
			return err
		}
		if len(input) > bus.MaxPayload-1024 {
			alert = "failed"
			out.Code, err = s.cancel(ctx, tx, r, ErrInvalid)
			return err
		}
		err = s.Repo.ActivateJob(ctx, tx, in.JobId, r.Attempt, in.StreamName, in.StreamSequence, in.DeliveryNo)
		audit.Job(r.Job.JobId, bus.Name[r.Job.Kind], "active", "", r.Attempt, r.Job.InputId, int(r.Generation), r.Failures,
			r.Job.Expected.GetSnapshot(), r.Job.Expected.GetAccessRevision(), r.Job.Expected.GetConfigRevision(), r.Job.Expected.GetInputRevision())
		out = &pb.ContextReply{Code: bus.OK, Scope: &pb.Scope{JobId: in.JobId, AttemptId: r.Attempt, Grant: s.grant(r)}, Bound: r.Job.Expected, InputJson: input, ExpiresAtUnixMs: r.Job.ExpiresAtUnixMs}
		return err
	})
	if err != nil {
		metrics.Error("job", "internal")
		slog.Warn("begin_failed", "kind", int32(in.Job.Kind))
		return &pb.ContextReply{Code: bus.Retry}
	}
	if alert != "" && s.Notify != nil {
		s.Notify(alert, "stale_version")
	}
	return out
}
func (s *Service) scoped(ctx context.Context, tx pgx.Tx, sc *pb.Scope) (*Run, error) {
	r, err := s.Load(ctx, tx, sc.JobId)
	if err != nil {
		return nil, err
	}
	if r.Status != "active" || r.Attempt != sc.AttemptId || !hmac.Equal(s.grant(r), sc.Grant) {
		return nil, ErrStale
	}
	return r, s.current(ctx, tx, r)
}
func (s *Service) read(ctx context.Context, q *pb.Read) *pb.ReadReply {
	out := &pb.ReadReply{Code: bus.Rejected}
	err := s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		r, err := s.scoped(ctx, tx, q.Scope)
		if err != nil {
			return err
		}
		if s.Read == nil || r.Job.Kind == bus.Extract || r.Job.Kind != bus.NPC && (q.GetRestrictions() != nil || q.GetPlans() != nil) {
			return ErrInvalid
		}
		out.PageJson, err = s.Read(ctx, tx, r, q)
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

func (s *Service) Receipt(ctx context.Context, id, attempt, reason string, d *pb.Deliver) *pb.Receipt {
	out := &pb.Receipt{JobId: id, AttemptId: attempt, Code: bus.Stale}
	var send func() pb.Code
	var alert string
	err := s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		r, err := s.Load(ctx, tx, id)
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
				return s.Repo.IncrementJobFailures(ctx, tx, id)
			}
			metrics.Error("job", reason)
			alert = "failed"
			if reason == "stale" {
				alert = "stale"
				out.Code = bus.Stale
				return s.transition(ctx, tx, r, "superseded", reason)
			}
			out.Code = bus.Rejected
			if r.Job.Kind == bus.NPC {
				slotStatus := "failed"
				if reason == "skip" {
					slotStatus = "skipped"
				}
				if e := s.Repo.SetNPCSlotTerminalByJob(ctx, tx, id, slotStatus); e != nil {
					return e
				}
			}
			return s.transition(ctx, tx, r, "failed", reason)
		}
		if d == nil {
			if r.Status == "pending" {
				out.Code = bus.Retry
			}
			return nil
		}
		if !proto.Equal(r.Job.Expected, d.Bound) || s.Reserve == nil || !deliverable(r.Job.Kind, d) {
			out.Code = bus.Rejected
			return nil
		}
		checked, err := s.scoped(ctx, tx, d.Scope)
		if checked == nil {
			out.Code = bus.Stale
			return nil
		}
		if err == nil {
			send, err = s.Reserve(ctx, tx, r, d)
		}
		if err != nil {
			send = nil
			if r.Job.Kind == bus.Battle {
				alert = "stale"
				if errors.Is(err, ErrInvalid) {
					alert = "failed"
				}
			}
			out.Code, err = s.cancel(ctx, tx, r, err)
			if err == nil && r.Job.Kind == bus.NPC {
				if e := s.Repo.ResetNPCJobSlot(ctx, tx, id); e != nil {
					return e
				}
			}
			return err
		}
		if r.Job.Kind == bus.Answer || r.Job.Kind == bus.Battle {
			if err := s.Repo.MarkDeliverySending(ctx, tx, r.Job.JobId); err != nil {
				return err
			}
		}
		return s.transition(ctx, tx, r, "sending", "")
	})
	if err != nil {
		out.Code = bus.Retry
		return out
	}
	if send != nil {
		out.Code = send()
	}
	if alert != "" && s.Notify != nil {
		s.Notify(alert, reason)
	}
	return out
}
func (s *Service) handle(ctx context.Context, m *nats.Msg) {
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
		out = s.Begin(ctx, v)
	case *pb.Read:
		out = s.read(ctx, v)
	case *pb.Status:
		out = s.Receipt(ctx, v.JobId, v.AttemptId, "", nil)
	case *pb.Fail:
		out = s.Receipt(ctx, v.JobId, v.AttemptId, v.ReasonCode, nil)
	case *pb.Deliver:
		out = s.Receipt(ctx, v.Scope.JobId, v.Scope.AttemptId, "", v)
	}
	data, err := proto.Marshal(out)
	if err != nil || m.Respond(data) != nil {
		metrics.Error("nats", "publish")
		slog.Warn("core_reply_failed")
	}
}
func (s *Service) Accept(ctx context.Context, v *pb.PublicResult) error {
	var after func()
	err := s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		fresh, err := s.Repo.InsertResultInbox(ctx, tx, v.ResultId, v.JobId, v.AttemptId)
		if err != nil || !fresh {
			return err
		}
		r, err := s.Load(ctx, tx, v.JobId)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.Status != "active" || r.Attempt != v.AttemptId || !proto.Equal(r.Job.Expected, v.Bound) || !publicResult(r.Job.Kind, v) {
			return nil
		}
		if s.Apply == nil {
			return ErrPending
		}
		if err = s.current(ctx, tx, r); err == nil {
			// A bad result must roll back all partial projection writes, but keep the inbox disposition.
			err = pgx.BeginFunc(ctx, tx, func(child pgx.Tx) error {
				var e error
				after, e = s.Apply(ctx, child, r, v)
				return e
			})
		}
		if err != nil {
			after = nil
			if errors.Is(err, ErrInvalid) && s.Notify != nil {
				after = func() { s.Notify("failed", "invalid") }
			}
			_, err = s.cancel(ctx, tx, r, err)
			return err
		}
		if err = s.transition(ctx, tx, r, "accepted", ""); err != nil {
			return err
		}
		return s.Repo.AcceptResultInbox(ctx, tx, v.ResultId)
	})
	if err == nil && after != nil {
		after()
	}
	return err
}
func (s *Service) result(ctx context.Context, m js.Msg) {
	var v pb.PublicResult
	if err := bus.Decode(m.Subject(), m.Data(), &v); err != nil {
		metrics.Error("protocol", "invalid_job")
		slog.Warn("bad_result")
		_ = m.Term()
		return
	}
	if err := s.Accept(ctx, &v); err != nil {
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
func (s *Service) Serve(ctx context.Context) error {
	for _, subject := range bus.Core {
		sub, err := s.Bus.NC.Subscribe(subject, func(m *nats.Msg) {
			c, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			s.handle(c, m)
		})
		if err != nil {
			return err
		}
		defer func() { _ = sub.Unsubscribe() }()
	}
	for _, c := range s.Bus.Consumers {
		cc, err := c.Consume(func(m js.Msg) { s.result(ctx, m) }, js.PullMaxMessages(1))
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
			if err := s.PublishOutbox(ctx); err != nil {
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

// Code maps the stored status to the protocol code.
func (r *Run) Code() pb.Code { return r.code() }

// Grant returns the HMAC grant for one active attempt.
func (s *Service) Grant(r *Run) []byte { return s.grant(r) }

// ReadRequest handles a scoped tool request with its own transaction.
func (s *Service) ReadRequest(ctx context.Context, q *pb.Read) *pb.ReadReply { return s.read(ctx, q) }
