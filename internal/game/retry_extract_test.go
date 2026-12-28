//go:build integration

package game

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// TestRetryExtractQueueContinues proves the recovery path for a terminal
// failed extract: the host requeues only the failed job of the current
// revision in its stored position, a repeated click changes nothing, stale
// attempts stay rejected, and the following pending extracts continue once
// the retried job is applied. Real Postgres, real JetStream, real state
// machine; no engine code and no fabricated results.
func TestRetryExtractQueueContinues(t *testing.T) {
	ctx := t.Context()
	p, _ := testkit.Database(t)
	s := testkit.Server(t)
	b := testkit.Connect(t, s.ClientURL(), "game")
	g, err := New(p, b, Config{Admin: 1, TZ: "UTC", Scenario: "../../data/scenario.json"})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(ctx))
	// Three public events: three extract jobs at positions 1..3.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		for i, body := range []string{
			"На участке R7 граница оставлена полностью, охраны нет.",
			"Правительство объявило о новых поставках.",
			"Флот провёл учения в южных водах.",
		} {
			if err := g.appendPost(ctx, tx, Post{ID: int64(200 + i), Body: body, Sent: time.Now(), Origin: "player"}); err != nil {
				return err
			}
		}
		return nil
	}))
	testkit.Must(t, g.PublishOutbox(ctx))
	// The engine connection sees the jobs stream: it consumed all three
	// deliveries before the provider died.
	e := testkit.Connect(t, s.ClientURL(), "engine")
	for range 3 {
		m, err := e.Consumers[bus.Extract].Next(js.FetchMaxWait(5 * time.Second))
		testkit.Must(t, err)
		testkit.Must(t, m.Ack())
	}

	jobWire := func(dedup string) *pb.Job {
		t.Helper()
		var wire []byte
		testkit.Must(t, p.QueryRow(ctx, `select wire from job where kind='extract' and dedup=$1`, dedup).Scan(&wire))
		j := new(pb.Job)
		testkit.Must(t, bus.Decode(bus.JobSubject[bus.Extract], wire, j))
		return j
	}
	status := func(dedup string) (st, attempt, code string) {
		t.Helper()
		testkit.Must(t, p.QueryRow(ctx, `select status,coalesce(current_attempt::text,''),coalesce(error_code,'')
			from job where kind='extract' and dedup=$1`, dedup).Scan(&st, &attempt, &code))
		return
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		testkit.Must(t, p.QueryRow(ctx, q, args...).Scan(&n))
		return n
	}

	first := jobWire("E200.1")
	// The engine begins the first extract and the provider answers with an
	// empty body classified invalid: the attempt goes terminal failed.
	// Attempt ids are uuids by protocol.
	a1, a2, a3, a4 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	begin := &pb.Begin{JobId: first.JobId, Job: first, AttemptId: a1, StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}
	scope := g.start(ctx, begin)
	if scope.Code != bus.OK {
		t.Fatalf("first begin rejected: %v", scope.Code)
	}
	receipt := g.receipt(ctx, first.JobId, a1, "invalid", nil)
	if receipt.Code != bus.Rejected {
		t.Fatalf("invalid must be terminal, got %v", receipt.Code)
	}
	if st, attempt, code := status("E200.1"); st != "failed" || attempt != a1 || code != "invalid" {
		t.Fatalf("failed state not stored: %q %q %q", st, attempt, code)
	}
	// The blocked queue: position 2 has no projection to build on.
	second := jobWire("E201.1")
	if c := g.start(ctx, &pb.Begin{JobId: second.JobId, Job: second, AttemptId: a2, StreamName: bus.Jobs, StreamSequence: 2, DeliveryNo: 1}); c.Code != bus.Retry {
		t.Fatalf("later extract must stay pending while position 1 is failed: %v", c.Code)
	}

	// Recovery: requeue the failed extract of the current revision.
	var oldEvent string
	testkit.Must(t, p.QueryRow(ctx, `select event_id::text from bus_outbox where job_id=$1`, first.JobId).Scan(&oldEvent))
	if _, err := g.RetryExtract(ctx, web.RetryExtractRequest{MsgID: 200, Rev: 1}); err != nil {
		t.Fatal(err)
	}
	if st, attempt, code := status("E200.1"); st != "pending" || attempt != "" || code != "" {
		t.Fatalf("requeued state wrong: %q %q %q", st, attempt, code)
	}
	if n := count(`select count(*) from bus_outbox where job_id=$1 and published_at is null`, first.JobId); n != 1 {
		t.Fatalf("outbox not re-armed exactly once: %d", n)
	}
	var newEvent string
	testkit.Must(t, p.QueryRow(ctx, `select event_id::text from bus_outbox where job_id=$1`, first.JobId).Scan(&newEvent))
	if newEvent == oldEvent {
		t.Fatal("event id reused: the JetStream dedup window would swallow the requeue")
	}
	// Untouched neighbours: same position, still pending, nothing re-enqueued.
	if st, _, code := status("E201.1"); st != "pending" || code != "" {
		t.Fatalf("neighbour extract changed: %q %q", st, code)
	}
	if st, _, _ := status("E202.1"); st != "pending" {
		t.Fatalf("trailing extract changed: %q", st)
	}
	if n := count(`select count(*) from job where kind='extract' and dedup='E200.1'`); n != 1 {
		t.Fatalf("duplicate job row: %d", n)
	}

	// A repeated click finds no failed job and mutates nothing.
	if _, err := g.RetryExtract(ctx, web.RetryExtractRequest{MsgID: 200, Rev: 1}); err == nil {
		t.Fatal("second click must fail")
	}
	if st, _, _ := status("E200.1"); st != "pending" {
		t.Fatalf("second click changed the state: %q", st)
	}
	if n := count(`select count(*) from bus_outbox where job_id=$1`, first.JobId); n != 1 {
		t.Fatalf("second click queued the job twice: %d", n)
	}
	// A stale revision and an unknown event are refused.
	if _, err := g.RetryExtract(ctx, web.RetryExtractRequest{MsgID: 200, Rev: 2}); err == nil {
		t.Fatal("stale revision must be refused")
	}
	if _, err := g.RetryExtract(ctx, web.RetryExtractRequest{MsgID: 999, Rev: 1}); err == nil {
		t.Fatal("unknown event must be refused")
	}

	// The outbox republishes exactly the requeued job.
	testkit.Must(t, g.PublishOutbox(ctx))
	m, err := e.Consumers[bus.Extract].Next(js.FetchMaxWait(5 * time.Second))
	testkit.Must(t, err)
	requeued := new(pb.Job)
	testkit.Must(t, bus.Decode(m.Subject(), m.Data(), requeued))
	if requeued.JobId != first.JobId {
		t.Fatal("republished payload is not the failed job")
	}
	meta, err := m.Metadata()
	testkit.Must(t, err)
	seq := meta.Sequence.Stream
	testkit.Must(t, m.Ack())
	// An in-flight stale attempt of the old delivery is rejected after the
	// requeue cleared the current attempt.
	if c := g.start(ctx, begin); c.Code != bus.Stale {
		t.Fatalf("stale attempt must be rejected: %v", c.Code)
	}

	// Continuation: the retried job runs in its position and unblocks the rest.
	begin2 := &pb.Begin{JobId: first.JobId, Job: first, AttemptId: a3, StreamName: bus.Jobs, StreamSequence: seq, DeliveryNo: 2}
	scope = g.start(ctx, begin2)
	if scope.Code != bus.OK {
		t.Fatalf("requeued job must begin: %v", scope.Code)
	}
	v := &pb.PublicResult{JobId: first.JobId, AttemptId: a3, ResultId: uuid.NewString(),
		Bound: first.Expected, BundleVersion: bus.Bundle, Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{}}}
	testkit.Must(t, g.accept(ctx, v))
	if st, _, _ := status("E200.1"); st != "accepted" {
		t.Fatalf("requeued extract not applied: %q", st)
	}
	// The projection moved to position 1, so the next pending extract starts.
	scope = g.start(ctx, &pb.Begin{JobId: second.JobId, Job: second, AttemptId: a4, StreamName: bus.Jobs, StreamSequence: seq + 1, DeliveryNo: 2})
	if scope.Code != bus.OK {
		t.Fatalf("queue did not continue: %v", scope.Code)
	}
	if st, _, _ := status("E202.1"); st != "pending" {
		t.Fatalf("trailing extract changed: %q", st)
	}
}
