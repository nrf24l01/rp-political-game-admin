//go:build integration

package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func newJournalBus(t *testing.T) *bus.Bus {
	t.Helper()
	srv := testkit.Server(t)
	b := testkit.Connect(t, srv.ClientURL(), "game")
	return b
}

// journalConsumer returns the durable llmlog pull consumer.
func journalConsumer(t *testing.T, b *bus.Bus) jetstream.Consumer {
	t.Helper()
	con, err := b.JS.Consumer(t.Context(), bus.LLMLog, "llmlog")
	testkit.Must(t, err)
	return con
}

// readJournal drains exactly n acknowledged messages from the journal
// stream and returns their Nats-Msg-Id plus decoded payloads.
func readJournal(t *testing.T, b *bus.Bus, n int) ([]string, []llmlog.Record, [][]llmlog.Chunk) {
	t.Helper()
	con := journalConsumer(t, b)
	ids, records, chunkSets := make([]string, 0, n), make([]llmlog.Record, 0, n), make([][]llmlog.Chunk, 0, n)
	for len(records) < n {
		msg, err := con.Next(jetstream.FetchMaxWait(3 * time.Second))
		testkit.Must(t, err)
		ids = append(ids, msg.Headers().Get("Nats-Msg-Id"))
		testkit.Must(t, msg.Ack())
		if llmlog.IsChunk(msg.Data()) {
			var c llmlog.Chunk
			testkit.Must(t, json.Unmarshal(msg.Data(), &c))
			chunkSets = append(chunkSets, []llmlog.Chunk{c})
			records = append(records, llmlog.Record{AttemptID: c.AttemptID})
			continue
		}
		rec, ok := llmlog.Parse(msg.Data())
		testkit.Must(t, err)
		if !ok {
			t.Fatalf("journal message did not parse: %s", msg.Data())
		}
		records = append(records, rec)
		chunkSets = append(chunkSets, nil)
	}
	return ids, records, chunkSets
}

// assertNoMore checks the journal carries nothing else within a bounded wait.
func assertNoMore(t *testing.T, b *bus.Bus) {
	t.Helper()
	con := journalConsumer(t, b)
	if msg, err := con.Next(jetstream.FetchMaxWait(700 * time.Millisecond)); err == nil {
		t.Fatalf("unexpected extra journal message, id=%s data=%s", msg.Headers().Get("Nats-Msg-Id"), msg.Data())
	}
}

func bigBody(pad string, size int) string {
	return pad + strings.Repeat("х", size) + pad
}

// Regression: the begin and the finish of one attempt must both reach the
// stream, each with its own message id, and a republish of the same payload
// (a publish retry) must deduplicate instead of duplicating the row.
func TestJournalBeginFinishBothArrive(t *testing.T) {
	b := newJournalBus(t)
	ctx := context.Background()
	rec := llmlog.Record{
		AttemptID: llmlog.NewID(), StartedAt: time.Now().Add(-time.Second),
		Model: "test-model", Stage: "npc", Task: "npc",
		RequestBody: `{"prompt":"hi"}`,
	}
	// Begin as the recorder emits it: unpaired, status incomplete.
	begin := rec
	begin.Status = "incomplete"
	publishJournal(ctx, b, begin)
	// A transient broker hiccup: the same payload is sent twice before an
	// ack arrives. The message id must deduplicate it in the broker.
	publishJournal(ctx, b, begin)
	// Finish closes the attempt.
	finish := rec
	now := time.Now()
	finish.FinishedAt, finish.Status = &now, "ok"
	finish.ResponseBody = `{"text":"done"}`
	publishJournal(ctx, b, finish)

	ids, records, _ := readJournal(t, b, 2)
	if records[0].Status != "incomplete" || records[1].Status != "ok" {
		t.Fatalf("expected incomplete then ok, got %s then %s", records[0].Status, records[1].Status)
	}
	if ids[0] == ids[1] {
		t.Fatalf("begin and finish share one message id %q: the broker suppressed the finish", ids[0])
	}
	assertNoMore(t, b)
}

// Regression: the journal sink receives the HTTP call context, which is
// already canceled by the time the background delivery runs. Delivery must
// still happen.
func TestJournalDeliversWithCanceledSourceContext(t *testing.T) {
	b := newJournalBus(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := llmlog.Record{
		AttemptID: llmlog.NewID(), StartedAt: time.Now(),
		Model: "test-model", Stage: "answer", Task: "answer",
		Status: "ok", RequestBody: `{"q":1}`, ResponseBody: `{"a":2}`,
	}
	publishJournal(ctx, b, rec)

	_, records, _ := readJournal(t, b, 1)
	if records[0].AttemptID != rec.AttemptID {
		t.Fatalf("record lost when the source context was canceled: got attempt %s", records[0].AttemptID)
	}
	assertNoMore(t, b)
}

// Regression: oversized bodies travel as chunks; the begin and the finish of
// the same attempt both split request_body, so chunk message ids must carry
// the phase or the finish chunks are suppressed and the stored body is
// incomplete. The consumer side must be able to reassemble both bodies.
func TestJournalChunksUniquePerPhase(t *testing.T) {
	b := newJournalBus(t)
	ctx := context.Background()
	attempt := llmlog.NewID()
	req := bigBody(`{"q":"`, 800<<10)
	begin := llmlog.Record{
		AttemptID: attempt, StartedAt: time.Now(),
		Model: "test-model", Stage: "battle", Task: "battle",
		Status: "incomplete", RequestBody: req,
	}
	publishJournal(ctx, b, begin)
	finish := begin
	now := time.Now()
	finish.FinishedAt, finish.Status = &now, "ok"
	finish.ResponseBody = bigBody(`{"a":"`, 800<<10)
	publishJournal(ctx, b, finish)

	// Head counts: begin has request parts only; finish has both bodies.
	beginHead, err := llmlog.SplitRecord(begin)
	testkit.Must(t, err)
	finishHead, err := llmlog.SplitRecord(finish)
	testkit.Must(t, err)
	total := len(beginHead) + len(finishHead)
	ids, records, chunkSets := readJournal(t, b, total)
	if len(ids) != total {
		t.Fatalf("expected %d journal messages, got %d", total, len(ids))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("duplicate message id %q: a phase was suppressed", id)
		}
		seen[id] = true
	}
	// Reassemble every body from the delivered chunks. The metadata head
	// names the phase; the chunks that follow it belong to that phase.
	var beginParts, finishReqParts, finishRespParts []llmlog.Chunk
	phase := ""
	for i, rec := range records {
		if chunks := chunkSets[i]; len(chunks) == 1 {
			if rec.AttemptID != attempt {
				t.Fatalf("foreign attempt %s in the journal", rec.AttemptID)
			}
			switch {
			case phase == "begin" && chunks[0].Field == llmlog.FieldRequest:
				beginParts = append(beginParts, chunks[0])
			case phase == "finish" && chunks[0].Field == llmlog.FieldRequest:
				finishReqParts = append(finishReqParts, chunks[0])
			case phase == "finish" && chunks[0].Field == llmlog.FieldResponse:
				finishRespParts = append(finishRespParts, chunks[0])
			default:
				t.Fatalf("chunk %d out of phase %q: %+v", i, phase, chunks[0])
			}
			continue
		}
		if rec.AttemptID != attempt {
			t.Fatalf("foreign attempt %s in the journal", rec.AttemptID)
		}
		if rec.Status == "incomplete" {
			phase = "begin"
		} else {
			phase = "finish"
		}
	}
	if got, err := llmlog.JoinChunks(beginParts); err != nil || got != req {
		t.Fatalf("begin request body not reassembled: %v", err)
	}
	if got, err := llmlog.JoinChunks(finishReqParts); err != nil || got != req {
		t.Fatalf("finish request body not reassembled: %v", err)
	}
	if got, err := llmlog.JoinChunks(finishRespParts); err != nil || got != finish.ResponseBody {
		t.Fatalf("finish response body not reassembled: %v", err)
	}
	assertNoMore(t, b)
}

// slowJetStream delays every publish, so a delivery is genuinely in flight
// when shutdown begins.
type slowJetStream struct {
	jetstream.JetStream
	delay time.Duration
}

func (s slowJetStream) Publish(ctx context.Context, subj string, data []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	time.Sleep(s.delay)
	return s.JetStream.Publish(ctx, subj, data, opts...)
}

// Regression: the sink must detach the delivery from the canceled HTTP
// context and shutdown must wait for pending deliveries before the broker
// connection drains.
func TestSinkDeliversAfterCancelAndShutdownWaits(t *testing.T) {
	b := newJournalBus(t)
	const delay = 300 * time.Millisecond
	b.JS = slowJetStream{JetStream: b.JS, delay: delay}
	var journal sync.WaitGroup
	sink := llmlogSink(b, &journal)

	attempt := llmlog.NewID()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	begin := llmlog.Record{
		AttemptID: attempt, StartedAt: time.Now(),
		Model: "test-model", Stage: "extract", Task: "extract",
		Status: "incomplete", RequestBody: `{"x":1}`,
	}
	sink(ctx, begin)
	finish := begin
	now := time.Now()
	finish.FinishedAt, finish.Status, finish.ResponseBody = &now, "ok", `{"y":2}`
	sink(ctx, finish)

	// Shutdown starts immediately, while both deliveries are in flight.
	start := time.Now()
	shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	testkit.Must(t, waitJournal(&journal)(shutdownCtx))
	if elapsed := time.Since(start); elapsed < delay {
		t.Fatalf("shutdown returned in %v without waiting for deliveries", elapsed)
	}

	ids, records, _ := readJournal(t, b, 2)
	var beginSeen, finishSeen bool
	for _, rec := range records {
		switch rec.Status {
		case "incomplete":
			beginSeen = true
		case "ok":
			finishSeen = true
		}
	}
	if !beginSeen || !finishSeen {
		t.Fatalf("expected one incomplete and one ok record, got %+v", records)
	}
	if ids[0] == ids[1] {
		t.Fatalf("begin and finish share one message id %q", ids[0])
	}
	assertNoMore(t, b)
}

// The message id must stay constant across publish retries: a redelivery of
// the same payload deduplicates instead of creating a second stream entry.
func TestPublishRetryKeepsStableMessageID(t *testing.T) {
	b := newJournalBus(t)
	rec := llmlog.Record{
		AttemptID: llmlog.NewID(), StartedAt: time.Now(),
		Model: "test-model", Stage: "review", Task: "review",
		Status: "ok", RequestBody: `{"r":1}`, ResponseBody: `{"z":2}`,
	}
	payloads, err := llmlog.SplitRecord(rec)
	testkit.Must(t, err)
	for round := 0; round < 3; round++ {
		for _, payload := range payloads {
			publishJournal(context.Background(), b, payload)
		}
	}
	ids, _, _ := readJournal(t, b, len(payloads))
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("retry produced a second stream entry with id %q", id)
		}
		seen[id] = true
	}
	assertNoMore(t, b)
}
