//go:build integration

package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"google.golang.org/protobuf/proto"
)

const testAckWait = 300 * time.Millisecond

// Synchronous Core subscriptions let the test order replies, drop them, and
// inspect the broker while a workflow or delivery is still outstanding.
type mockGame struct {
	*bus.Bus
	requests        *nats.Subscription
	grantTTL        time.Duration
	deliveryTimeout time.Duration
}

func setupGame(t *testing.T) *mockGame {
	t.Helper()
	g := testkit.Connect(t, testkit.Server(t).ClientURL(), "game")
	testkit.Must(t, g.Setup(t.Context(), testAckWait))
	sub, err := g.NC.SubscribeSync("game.v1.>")
	testkit.Must(t, err)
	testkit.Must(t, g.NC.Flush())
	return &mockGame{Bus: g, requests: sub, grantTTL: time.Minute, deliveryTimeout: testAckWait / 3}
}

func (g *mockGame) start(t *testing.T, work Workflow) *bus.Bus {
	t.Helper()
	b := testkit.Connect(t, g.NC.ConnectedUrl(), "engine")
	w := newWorker(b, work, Config{Slots: 2, Heartbeat: testAckWait / 6, DeliveryTimeout: g.deliveryTimeout, RetryBase: 40 * time.Millisecond})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("worker did not drain")
		}
	})
	return b
}

func (g *mockGame) post(t *testing.T, kind pb.Kind) *pb.Job {
	t.Helper()
	job := &pb.Job{
		JobId: uuid.NewString(), GameId: "1", Kind: kind, InputId: uuid.NewString(),
		Expected: &pb.Versions{Snapshot: 7}, BundleVersion: bus.Bundle,
		ExpiresAtUnixMs: time.Now().Add(time.Minute).UnixMilli(),
	}
	data, err := proto.Marshal(job)
	testkit.Must(t, err)
	testkit.Must(t, g.Publish(t.Context(), bus.Jobs, bus.JobSubject[kind], uuid.NewString(), data))
	return job
}

func (g *mockGame) request(t *testing.T, subject string, req proto.Message) *nats.Msg {
	t.Helper()
	m, err := g.requests.NextMsg(3 * time.Second)
	testkit.Must(t, err)
	if m.Subject != subject {
		t.Fatalf("got %s, want %s", m.Subject, subject)
	}
	testkit.Must(t, bus.Decode(subject, m.Data, req))
	return m
}

func respond(t *testing.T, m *nats.Msg, out proto.Message) {
	t.Helper()
	data, err := proto.Marshal(out)
	testkit.Must(t, err)
	testkit.Must(t, m.Respond(data))
}

func (g *mockGame) begin(t *testing.T, job *pb.Job, code pb.Code) *pb.Begin {
	t.Helper()
	req := new(pb.Begin)
	m := g.request(t, bus.Begin, req)
	if !proto.Equal(req.Job, job) || req.JobId != job.JobId || req.StreamName != bus.Jobs {
		t.Fatal("Begin did not carry the original Job and stream")
	}
	reply := &pb.ContextReply{Code: code}
	if code == bus.OK {
		reply.Scope = &pb.Scope{JobId: req.JobId, AttemptId: req.AttemptId, Grant: make([]byte, 32)}
		reply.Bound, reply.InputJson = job.Expected, []byte(`{}`)
		reply.ExpiresAtUnixMs = min(job.ExpiresAtUnixMs, time.Now().Add(g.grantTTL).UnixMilli())
	}
	respond(t, m, reply)
	return req
}

func (g *mockGame) waitForACK(t *testing.T) {
	t.Helper()
	stream, err := g.JS.Stream(t.Context(), bus.Jobs)
	testkit.Must(t, err)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		info, err := stream.Info(t.Context())
		testkit.Must(t, err)
		if info.State.Msgs == 0 {
			pending, _, err := g.requests.Pending()
			testkit.Must(t, err)
			if pending != 0 {
				t.Fatalf("%d unexpected Core requests", pending)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job was not acknowledged")
}

func TestT03DeathRedeliveryAndLiveHeartbeat(t *testing.T) {
	g := setupGame(t)
	started := make(chan struct{})
	first := g.start(t, func(ctx context.Context, _ pb.Kind, _ *pb.ContextReply) (*pb.PublicResult, []byte, error) {
		close(started)
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	job := g.post(t, bus.Extract)
	old := g.begin(t, job, bus.OK)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("workflow did not start")
	}
	// Abrupt connection loss: the first worker cannot ACK or NAK the job.
	first.NC.Close()
	release := make(chan struct{})
	replacement := g.start(t, func(ctx context.Context, _ pb.Kind, _ *pb.ContextReply) (*pb.PublicResult, []byte, error) {
		select {
		case <-release:
			return &pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{}}}, nil, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	})
	next := g.begin(t, job, bus.OK)
	if old.StreamSequence != 1 || old.DeliveryNo != 1 || next.StreamSequence != old.StreamSequence ||
		next.DeliveryNo != 2 || next.AttemptId == old.AttemptId {
		t.Fatal("redelivery did not carry the broker coordinates and a fresh attempt ID")
	}
	// A second pull on the same durable would see a missing InProgress.
	_, err := replacement.Consumers[bus.Extract].Next(js.FetchMaxWait(3 * testAckWait))
	if !errors.Is(err, nats.ErrTimeout) {
		t.Fatalf("unexpected pull during live workflow: %v", err)
	}
	info, err := replacement.Consumers[bus.Extract].Info(t.Context())
	testkit.Must(t, err)
	if info.Delivered.Consumer != 2 || info.NumAckPending != 1 {
		t.Fatal("live job was redelivered or acknowledged prematurely")
	}
	close(release)
	msg, err := g.Consumers[bus.Extract].Next(js.FetchMaxWait(2 * time.Second))
	testkit.Must(t, err)
	var result pb.PublicResult
	testkit.Must(t, bus.Decode(bus.ResultSubject[bus.Extract], msg.Data(), &result))
	if result.JobId != job.JobId || result.AttemptId != next.AttemptId || !proto.Equal(result.Bound, job.Expected) ||
		result.ResultId != msg.Headers().Get(nats.MsgIdHdr) {
		t.Fatal("incorrect public result identity, version or deduplication key")
	}
	testkit.Must(t, msg.Ack())
	g.waitForACK(t)
}

func TestT06LostDeliveryReply(t *testing.T) {
	for _, tc := range []struct {
		kind    pb.Kind
		subject string
		status  []pb.Code
	}{
		{bus.Battle, bus.DeliverBattle, []pb.Code{bus.Done}},
		{bus.Answer, bus.DeliverAnswer, []pb.Code{bus.InFlight, bus.Unknown}},
	} {
		t.Run(bus.Name[tc.kind], func(t *testing.T) {
			g := setupGame(t)
			if tc.kind == bus.Battle {
				// The draft grant expires during delivery. Status needs only IDs.
				g.grantTTL = 200 * time.Millisecond
				g.deliveryTimeout = time.Second
			}
			const private = `{"text":"private"}`
			g.start(t, func(_ context.Context, k pb.Kind, _ *pb.ContextReply) (*pb.PublicResult, []byte, error) {
				if k != tc.kind {
					t.Error("wrong workflow")
				}
				return nil, []byte(private), nil
			})
			job := g.post(t, tc.kind)
			attempt := g.begin(t, job, bus.OK)
			var d pb.Deliver
			g.request(t, tc.subject, &d) // Game sent the message, but its reply was lost.
			if d.Scope.AttemptId != attempt.AttemptId || d.Scope.JobId != job.JobId ||
				!proto.Equal(d.Bound, job.Expected) || string(d.GetBattleJson())+string(d.GetAnswerJson()) != private {
				t.Fatal("delivery did not match the authorized attempt")
			}
			for _, code := range tc.status {
				var status pb.Status
				m := g.request(t, bus.Status, &status)
				if status.JobId != job.JobId || status.AttemptId != attempt.AttemptId {
					t.Fatal("status checked a different attempt")
				}
				respond(t, m, &pb.Receipt{JobId: status.JobId, AttemptId: status.AttemptId, Code: code})
			}
			g.waitForACK(t)
			stream, err := g.JS.Stream(t.Context(), bus.Results)
			testkit.Must(t, err)
			if stream.CachedInfo().State.Msgs != 0 {
				t.Fatal("private result entered JetStream")
			}
		})
	}
}

func TestActiveAfterLostReplyRetriesIdenticalDelivery(t *testing.T) {
	g := setupGame(t)
	g.start(t, func(context.Context, pb.Kind, *pb.ContextReply) (*pb.PublicResult, []byte, error) {
		return nil, []byte(`{"text":"answer"}`), nil
	})
	job := g.post(t, bus.Answer)
	attempt := g.begin(t, job, bus.OK)
	var first, second pb.Deliver
	g.request(t, bus.DeliverAnswer, &first)
	receipt := &pb.Receipt{JobId: job.JobId, AttemptId: attempt.AttemptId, Code: bus.OK}
	respond(t, g.request(t, bus.Status, new(pb.Status)), receipt)
	retry := g.request(t, bus.DeliverAnswer, &second)
	if !proto.Equal(&first, &second) {
		t.Fatal("retry changed the attempt or payload")
	}
	respond(t, retry, receipt)
	g.waitForACK(t)
}

func TestFailureBudgetBelongsToGame(t *testing.T) {
	for reason, failure := range map[string]error{
		"invalid": ErrInvalid, "stale": ErrStale, "skip": ErrSkip, "provider": errors.New("private provider error"),
	} {
		t.Run(reason, func(t *testing.T) {
			g := setupGame(t)
			g.start(t, func(context.Context, pb.Kind, *pb.ContextReply) (*pb.PublicResult, []byte, error) {
				return nil, nil, fmt.Errorf("private details: %w", failure)
			})
			job := g.post(t, bus.NPC)
			g.begin(t, job, bus.Retry) // Projection not ready: no generation or Fail.
			for n := 1; ; n++ {
				attempt := g.begin(t, job, bus.OK)
				var fail pb.Fail
				m := g.request(t, bus.Fail, &fail)
				if fail.JobId != job.JobId || fail.AttemptId != attempt.AttemptId || fail.ReasonCode != reason {
					t.Fatal("unexpected failure report")
				}
				code := bus.Rejected
				if reason == "provider" && n < 5 {
					code = bus.Retry
				}
				respond(t, m, &pb.Receipt{JobId: fail.JobId, AttemptId: fail.AttemptId, Code: code})
				if code != bus.Retry {
					break
				}
			}
			g.waitForACK(t)
		})
	}
}
