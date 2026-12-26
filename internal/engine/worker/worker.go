// Package worker consumes JetStream jobs. It acquires one sending attempt,
// renews the broker heartbeat for the whole run, executes a workflow and
// settles the delivery with ACK or NAK. It owns no game rule.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"google.golang.org/protobuf/proto"
)

// Workflow returns a public EXTRACT/NPC result or a private BATTLE/ANSWER payload.
type Workflow func(context.Context, pb.Kind, *pb.ContextReply) (*pb.PublicResult, []byte, error)

// Workflow failures with a specific disposition. Other errors are transient and
// leave the retry budget to Game.
var (
	ErrInvalid = errors.New("invalid_after_repair")
	ErrStale   = errors.New("stale")
	ErrSkip    = errors.New("no_safe_npc_option")
)

// Config holds the worker timings. The zero value selects DefaultConfig, so a
// caller that only needs the documented behaviour passes nothing.
type Config struct {
	// Slots bounds concurrent model runs. Battle keeps a single pull of its own.
	Slots int
	// Heartbeat renews InProgress while Begin, generation and delivery run.
	Heartbeat time.Duration
	// DeliveryTimeout bounds one private delivery receipt.
	DeliveryTimeout time.Duration
	// RetryBase is the first NAK delay; delivery numbers double it up to 16x.
	RetryBase time.Duration
	// ControlTimeout bounds one Begin, Fail or Status request.
	ControlTimeout time.Duration
	// ModelTimeout bounds a single workflow run inside the job deadline.
	ModelTimeout time.Duration
	// DrainTimeout bounds the final connection flush after consumers drain.
	DrainTimeout time.Duration
}

// DefaultConfig returns the documented timings: heartbeat 20s under AckWait
// 90s, two model slots and a single battle pull.
func DefaultConfig() Config {
	return Config{
		Slots:           2,
		Heartbeat:       20 * time.Second,
		DeliveryTimeout: 90 * time.Second,
		RetryBase:       time.Second,
		ControlTimeout:  3 * time.Second,
		ModelTimeout:    10 * time.Minute,
		DrainTimeout:    2 * time.Second,
	}
}

func (c Config) normalized() Config {
	d := DefaultConfig()
	if c.Slots <= 0 {
		c.Slots = d.Slots
	}
	if c.Heartbeat <= 0 {
		c.Heartbeat = d.Heartbeat
	}
	if c.DeliveryTimeout <= 0 {
		c.DeliveryTimeout = d.DeliveryTimeout
	}
	if c.RetryBase <= 0 {
		c.RetryBase = d.RetryBase
	}
	if c.ControlTimeout <= 0 {
		c.ControlTimeout = d.ControlTimeout
	}
	if c.ModelTimeout <= 0 {
		c.ModelTimeout = d.ModelTimeout
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = d.DrainTimeout
	}
	return c
}

type worker struct {
	b    *bus.Bus
	work Workflow
	cfg  Config
	// slots bounds model runs; one token is taken after Begin returns OK.
	slots chan struct{}
}

func newWorker(b *bus.Bus, work Workflow, cfg Config) *worker {
	cfg = cfg.normalized()
	return &worker{b: b, work: work, cfg: cfg, slots: make(chan struct{}, cfg.Slots)}
}

// Run consumes jobs until cancellation, then drains the handlers before
// returning. The caller owns the connection.
func Run(ctx context.Context, b *bus.Bus, work Workflow) error {
	return newWorker(b, work, Config{}).run(ctx)
}

func (w *worker) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var pulls []js.ConsumeContext
	defer func() {
		cancel()
		for _, p := range pulls {
			p.Drain()
		}
		for _, p := range pulls {
			<-p.Closed()
		}
		if w.b.NC.IsConnected() && w.b.NC.FlushTimeout(w.cfg.DrainTimeout) != nil {
			metrics.Error("nats", "publish")
			slog.Warn("engine_flush_failed")
		}
	}()

	for _, k := range bus.Kinds {
		// Each pull processes one message synchronously. A single battle
		// pull limits expensive battles independently of the model slots.
		n := w.cfg.Slots
		if k == bus.Battle {
			n = 1
		}
		for range n {
			p, err := w.b.Consumers[k].Consume(func(m js.Msg) {
				w.handle(ctx, m)
			}, js.PullMaxMessages(1))
			if err != nil {
				return err
			}
			pulls = append(pulls, p)
		}
	}
	<-ctx.Done()
	return nil
}

func (w *worker) handle(ctx context.Context, m js.Msg) {
	meta, err := m.Metadata()
	job := new(pb.Job)
	invalid := bus.Decode(m.Subject(), m.Data(), job) != nil
	if err != nil || len(job.JobId) != 36 || uuid.Validate(job.JobId) != nil || job.JobId == uuid.Nil.String() {
		metrics.Error("protocol", "invalid_job")
		slog.Warn("engine_bad_job")
		metrics.WorkerAcks.WithLabelValues("unknown", "term").Inc()
		if m.Term() != nil {
			slog.Warn("engine_term_failed")
		}
		return
	}
	begin := &pb.Begin{
		Job: job, JobId: job.JobId, AttemptId: uuid.NewString(),
		StreamName: meta.Stream, StreamSequence: meta.Sequence.Stream, DeliveryNo: meta.NumDelivered,
	}

	// Renew throughout Begin, any wait for a model slot, generation and delivery.
	// Join the heartbeat before the final ACK/NAK so it cannot reset a delay.
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(w.cfg.Heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if m.InProgress() != nil {
					metrics.Error("nats", "unavailable")
					slog.Warn("engine_heartbeat_failed")
					cancel()
					return
				}
			}
		}
	}()
	var ack bool
	if invalid {
		ack = w.fail(ctx, begin, ErrInvalid)
	} else {
		ack = w.process(ctx, begin)
	}
	cancel()
	<-stopped
	if ack {
		metrics.WorkerAcks.WithLabelValues(bus.Name[begin.Job.Kind], "ack").Inc()
		err = m.Ack()
	} else {
		// Redeliveries include outages and projection waits. Only Game counts
		// provider failures; delivery number affects the backoff, never the budget.
		delay := w.cfg.RetryBase << min(meta.NumDelivered-1, 4)
		metrics.WorkerAcks.WithLabelValues(bus.Name[begin.Job.Kind], "nak").Inc()
		err = m.NakWithDelay(delay + rand.N(delay))
	}
	if err != nil {
		metrics.Error("nats", "publish")
		slog.Warn("engine_ack_failed")
	}
}

func (w *worker) process(ctx context.Context, begin *pb.Begin) bool {
	reply := new(pb.ContextReply)
	control, cancel := context.WithTimeout(ctx, w.cfg.ControlTimeout)
	err := w.b.Request(control, bus.Begin, begin, reply)
	cancel()
	if err != nil {
		return false
	}
	if reply.Code == bus.InFlight {
		// This Begin did not acquire the sending attempt. STALE for the
		// fresh attempt ID alone cannot confirm the prior delivery.
		code := w.status(ctx, begin, bus.InFlight)
		return code != bus.Stale && terminal(code)
	}
	if reply.Code != bus.OK {
		metrics.Error("job", "invalid")
		slog.Warn("engine_begin_refused", "code", int32(reply.Code), "kind", int32(begin.Job.Kind))
		return terminal(reply.Code)
	}
	if reply.Scope.JobId != begin.JobId || reply.Scope.AttemptId != begin.AttemptId {
		return false
	}

	job := begin.Job
	expiry := time.UnixMilli(min(job.ExpiresAtUnixMs, reply.ExpiresAtUnixMs))
	run, stop := context.WithDeadline(ctx, expiry)
	defer stop()
	select {
	case w.slots <- struct{}{}:
	case <-run.Done():
		return false
	}
	model, release := context.WithTimeout(run, w.cfg.ModelTimeout)
	model = audit.WithJob(model, job.JobId, begin.AttemptId)
	public, private, err := w.work(model, job.Kind, reply)
	release()
	<-w.slots
	if run.Err() != nil {
		return false
	}
	if err != nil {
		return w.fail(ctx, begin, err)
	}

	if subject, ok := bus.ResultSubject[job.Kind]; ok {
		if public == nil || len(private) != 0 {
			return w.fail(ctx, begin, ErrInvalid)
		}
		result := &pb.PublicResult{
			JobId: job.JobId, AttemptId: begin.AttemptId, ResultId: uuid.NewString(),
			BundleVersion: job.BundleVersion, Bound: reply.Bound, Result: public.Result,
		}
		if proto.Size(result) > bus.MaxPayload {
			return w.fail(ctx, begin, ErrInvalid)
		}
		wire, err := proto.Marshal(result)
		if err != nil || bus.Decode(subject, wire, new(pb.PublicResult)) != nil {
			return w.fail(ctx, begin, ErrInvalid)
		}
		return w.b.Publish(run, bus.Results, subject, result.ResultId, wire) == nil
	}

	d := &pb.Deliver{Scope: reply.Scope, Bound: reply.Bound}
	var subject string
	switch job.Kind {
	case bus.Battle:
		subject, d.Payload = bus.DeliverBattle, &pb.Deliver_BattleJson{BattleJson: private}
	case bus.Answer:
		subject, d.Payload = bus.DeliverAnswer, &pb.Deliver_AnswerJson{AnswerJson: private}
	default:
		return w.fail(ctx, begin, ErrInvalid)
	}
	if public != nil || len(private) == 0 || proto.Size(d) > bus.MaxPayload {
		return w.fail(ctx, begin, ErrInvalid)
	}
	return w.deliver(ctx, expiry, begin, subject, d)
}

func terminal(code pb.Code) bool {
	return code == bus.Done || code == bus.Unknown || code == bus.Stale || code == bus.Rejected
}

func (w *worker) receipt(ctx context.Context, timeout time.Duration, subject string, in proto.Message) pb.Code {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out pb.Receipt
	if w.b.Request(ctx, subject, in, &out) != nil {
		return pb.Code_CODE_UNSPECIFIED
	}
	return out.Code
}

func (w *worker) fail(ctx context.Context, begin *pb.Begin, err error) bool {
	reason := "provider"
	switch {
	case errors.Is(err, ErrInvalid):
		reason = "invalid"
	case errors.Is(err, ErrStale):
		reason = "stale"
	case errors.Is(err, ErrSkip):
		reason = "skip"
	}
	failure := &pb.Fail{JobId: begin.JobId, AttemptId: begin.AttemptId, ReasonCode: reason}
	code := w.receipt(ctx, w.cfg.ControlTimeout, bus.Fail, failure)
	if code == bus.InFlight {
		code = w.status(ctx, begin, code)
	}
	return terminal(code)
}

func (w *worker) status(ctx context.Context, begin *pb.Begin, code pb.Code) pb.Code {
	q := &pb.Status{JobId: begin.JobId, AttemptId: begin.AttemptId}
	for range 3 {
		if code == bus.InFlight {
			select {
			case <-ctx.Done():
				return bus.Retry
			case <-time.After(250 * time.Millisecond):
			}
		}
		code = w.receipt(ctx, w.cfg.ControlTimeout, bus.Status, q)
		if code != bus.InFlight {
			break
		}
	}
	return code
}

func (w *worker) deliver(ctx context.Context, expiry time.Time, begin *pb.Begin, subject string, d *pb.Deliver) bool {
	for range 2 {
		// Expiry forbids another draft transmission, but a send already in
		// progress still needs an ID-only Status check with its own deadline.
		timeout := min(w.cfg.DeliveryTimeout, time.Until(expiry))
		if timeout <= 0 {
			return false
		}
		code := w.receipt(ctx, timeout, subject, d)
		switch code {
		case bus.OK:
			return true
		case bus.InFlight:
			return terminal(w.status(ctx, begin, code))
		case pb.Code_CODE_UNSPECIFIED:
			// A lost receipt may hide a successful send. Only an active
			// attempt (Status OK) can retry Game's atomic reservation.
			if status := w.status(ctx, begin, code); status != bus.OK {
				return terminal(status)
			}
		default:
			return terminal(code)
		}
	}
	return false
}
