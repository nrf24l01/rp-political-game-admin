//go:build integration

package game

import (
	"context"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"google.golang.org/protobuf/proto"
	"testing"
	"time"
)

func TestT01T02Outbox(t *testing.T) {
	ctx := t.Context()
	p, _ := testkit.Database(t)
	_, err := p.Exec(ctx, `insert into game(id,tg_chat,events_thread,admin_user,tz,game_day,config) values(1,-1,1,1,'UTC','1936-06-02','{}')`)
	testkit.Must(t, err)
	s := testkit.Server(t)
	b := testkit.Connect(t, s.ClientURL(), "game")
	g, err := New(p, b, Config{})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := p.Begin(ctx)
	testkit.Must(t, err)
	j, err := g.enqueue(ctx, tx, bus.Extract, uuid.NewString(), 1, &pb.Versions{}, Meta{}, time.Now().Add(time.Hour))
	testkit.Must(t, err)
	testkit.Must(t, tx.Commit(ctx))
	// T01: the origin and outbox survive an unavailable broker.
	b.NC.Close()
	_ = g.PublishOutbox(ctx) // deferred, not lost
	var published *time.Time
	testkit.Must(t, p.QueryRow(ctx, `select published_at from bus_outbox`).Scan(&published))
	if published != nil {
		t.Fatal("outbox marked published without a broker")
	}
	b2 := testkit.Connect(t, s.ClientURL(), "game")
	g.Bus = b2
	g.Jobs.Bus = b2
	// T02: an ACK can be lost before published_at. The same event_id is replayed.
	var subject string
	var wire []byte
	var event string
	testkit.Must(t, p.QueryRow(ctx, `select b.event_id::text,b.subject,j.wire from bus_outbox b join job j on j.id=b.job_id`).Scan(&event, &subject, &wire))
	testkit.Must(t, g.Bus.Publish(ctx, bus.Jobs, subject, event, wire))
	_, err = p.Exec(ctx, `update bus_outbox set retry_at=now()`)
	testkit.Must(t, err)
	testkit.Must(t, g.PublishOutbox(ctx))
	testkit.Must(t, p.QueryRow(ctx, `select published_at from bus_outbox`).Scan(&published))
	if published == nil {
		t.Fatal("outbox not marked after recovered ACK")
	}
	e := testkit.Connect(t, s.ClientURL(), "engine")
	stream, err := g.Bus.JS.Stream(ctx, bus.Jobs)
	testkit.Must(t, err)
	if info := stream.CachedInfo(); info.State.Msgs != 1 {
		t.Fatalf("duplicate job messages: %d", info.State.Msgs)
	}
	msg, err := e.Consumers[bus.Extract].Next(js.FetchMaxWait(time.Second))
	testkit.Must(t, err)
	var got pb.Job
	testkit.Must(t, bus.Decode(msg.Subject(), msg.Data(), &got))
	if got.JobId != j.JobId {
		t.Fatal("wrong job")
	}
	g.Jobs.Prepare = func(context.Context, pgx.Tx, *Run) ([]byte, error) { return []byte("{}"), nil }
	begin := &pb.Begin{JobId: j.JobId, Job: j, AttemptId: uuid.NewString(), StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}
	first := g.start(ctx, begin)
	if first.Code != bus.OK || g.start(ctx, begin).Code != bus.OK {
		t.Fatal("non-idempotent begin")
	}
	old := first.Scope
	begin.StreamSequence = 2
	begin.AttemptId = uuid.NewString()
	current := begin.AttemptId
	if g.start(ctx, begin).Code != bus.OK {
		t.Fatal("new owner")
	}
	begin.StreamSequence = 1
	begin.AttemptId = old.AttemptId
	if g.start(ctx, begin).Code != bus.Stale {
		t.Fatal("old owner took over")
	}
	testkit.Must(t, msg.Ack())
	g.Jobs.Apply = func(ctx context.Context, tx pgx.Tx, r *Run, v *pb.PublicResult) (func(), error) {
		_, err := tx.Exec(ctx, "update game set head=head+1")
		return nil, err
	}
	v := &pb.PublicResult{JobId: j.JobId, AttemptId: old.AttemptId, ResultId: uuid.NewString(), Bound: j.Expected, BundleVersion: bus.Bundle, Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{}}}
	testkit.Must(t, g.accept(ctx, v))
	v.AttemptId = current
	v.ResultId = uuid.NewString()
	wire, err = proto.Marshal(v)
	testkit.Must(t, err)
	testkit.Must(t, e.Publish(ctx, bus.Results, bus.ResultSubject[bus.Extract], v.ResultId, wire))
	// Commit, lose both acknowledgements, then replay from durable storage.
	for i := 0; i < 2; i++ {
		m, err := g.Bus.Consumers[bus.Extract].Next(js.FetchMaxWait(time.Second))
		testkit.Must(t, err)
		got := new(pb.PublicResult)
		testkit.Must(t, bus.Decode(m.Subject(), m.Data(), got))
		testkit.Must(t, g.accept(ctx, got))
		if i == 0 {
			testkit.Must(t, m.Nak())
		} else {
			testkit.Must(t, m.Ack())
		}
	}
	begin.StreamSequence = 3
	if g.start(ctx, begin).Code != bus.Done {
		t.Fatal("generated twice")
	}
	var n int
	testkit.Must(t, p.QueryRow(ctx, "select head from game").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
}
