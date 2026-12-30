//go:build integration

package game

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// aclServerGame starts nats-server on the real deploy/nats.conf and returns
// the game connection and the server URL; the engine role publishes the
// journal in the test.
func aclServerGame(t *testing.T) (*bus.Bus, string) {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/nats.conf")
	if err != nil {
		t.Skipf("deploy/nats.conf unavailable: %v", err)
	}
	conf := strings.NewReplacer(
		"$NATS_GAME_USER", "game", "$NATS_GAME_PASSWORD", "gpw",
		"$NATS_ENGINE_USER", "engine", "$NATS_ENGINE_PASSWORD", "epw",
	).Replace(string(raw))
	confPath := filepath.Join(t.TempDir(), "nats.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := server.ProcessConfigFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Host, opts.Port, opts.HTTPPort, opts.JetStream, opts.StoreDir = "127.0.0.1", -1, -1, true, t.TempDir()
	srv, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("server not ready")
	}
	b, err := bus.Connect(context.Background(), "game", srv.ClientURL(), "game", "gpw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.NC.Close)
	return b, srv.ClientURL()
}

// The real consumer path: a record published by the engine lands in the DB
// redacted, idempotent on attempt id, and the web list/detail read it back.
func TestLLMLogStoreAndList(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	// Production ACL: only engine publishes the journal, only game consumes.
	b, serverURL := aclServerGame(t)
	g, err := New(db, b, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	go g.ServeLLMLog(ctx)
	time.Sleep(200 * time.Millisecond) // subscription settles

	start := time.Now().Add(-time.Minute)
	fin := start.Add(2 * time.Second)
	cost := 0.0025
	rec := llmlog.Record{
		AttemptID: "11111111-1111-1111-1111-111111111111", StartedAt: start, FinishedAt: &fin,
		Model: "m", Stage: "battle", Task: "battle", Status: "ok", HTTPStatus: 200,
		RequestBody: `{"api_key":"secret"}`, ResponseBody: `{"ok":1}`,
		TokensIn: 10, TokensOut: 5, CostUSD: &cost, DurationMS: 2000,
	}
	raw, err := json.Marshal(rec)
	testkit.Must(t, err)
	// Begin first, then finish: the consumer must keep the outcome. The two
	// publishes race inside the consumer, so ordering is asserted through the
	// repository path directly (the store treats a finish as authoritative).
	begin := rec
	begin.FinishedAt = nil
	begin.Status = "incomplete"
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreLLMCall(ctx, tx, begin.AttemptID, begin.StartedAt, begin.FinishedAt,
			begin.Model, begin.Stage, begin.Task, begin.Status, begin.HTTPStatus,
			llmlog.Redact(begin.RequestBody), llmlog.Redact(begin.ResponseBody), begin.Error,
			begin.TokensIn, begin.TokensOut, begin.CostUSD, begin.DurationMS, 0, 0,
			"", "", "", "")
	}))
	var st string
	testkit.Must(t, db.QueryRow(ctx, `select status from llm_call where attempt_id=$1`, rec.AttemptID).Scan(&st))
	if st != "incomplete" {
		t.Fatalf("begin not stored: %s", st)
	}
	// The engine role publishes the journal (the only publisher under ACL).
	engineConn, err := bus.Connect(ctx, "engine", serverURL, "engine", "epw")
	if err != nil {
		t.Fatal(err)
	}
	defer engineConn.NC.Close()
	if err := engineConn.NC.Publish(bus.LLMLogSubject, raw); err != nil {
		t.Fatal(err)
	}
	_ = engineConn.NC.Flush()
	waitFor(t, "llm record", func() bool {
		var n int
		if err := db.QueryRow(ctx, `select count(*) from llm_call`).Scan(&n); err != nil {
			return false
		}
		return n == 1
	})

	// Redelivery is a no-op.
	testkit.Must(t, b.NC.Publish(bus.LLMLogSubject, raw))
	waitFor(t, "no duplicate", func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from llm_call`).Scan(&n)
		return n == 1
	})

	// A metadata head expecting 2 parts with only part 1 stored: the detail
	// view marks the record incomplete instead of silently truncating.
	lost := llmlog.Record{
		AttemptID: "22222222-2222-2222-2222-222222222222", StartedAt: start,
		Model: "m", Stage: "answer", Task: "answer", Status: "ok",
		RequestParts: 2, ResponseParts: 0,
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreLLMCall(ctx, tx, lost.AttemptID, lost.StartedAt, lost.FinishedAt,
			lost.Model, lost.Stage, lost.Task, lost.Status, lost.HTTPStatus,
			llmlog.Redact(lost.RequestBody), llmlog.Redact(lost.ResponseBody), lost.Error,
			lost.TokensIn, lost.TokensOut, lost.CostUSD, lost.DurationMS,
			lost.RequestParts, lost.ResponseParts,
			"", "", "", "")
	}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreLLMCallPart(ctx, tx, lost.AttemptID, llmlog.FieldRequest, 1, "часть-1-")
	}))
	rawLost, err := g.LLMCall(ctx, lost.AttemptID)
	testkit.Must(t, err)
	lostFull := rawLost.(postgres.LLMCallFull)
	if lostFull.Status != "incomplete" || !strings.Contains(lostFull.Error, "тело запроса неполное") {
		t.Fatalf("lost part not surfaced: %+v", lostFull)
	}
	// Part 2 arrives: the record completes and the Cyrillic body joins
	// exactly.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreLLMCallPart(ctx, tx, lost.AttemptID, llmlog.FieldRequest, 2, "часть-2-кириллица-Ц")
	}))
	rawLost, err = g.LLMCall(ctx, lost.AttemptID)
	testkit.Must(t, err)
	lostFull = rawLost.(postgres.LLMCallFull)
	if lostFull.Status != "ok" || lostFull.RequestBody != "часть-1-часть-2-кириллица-Ц" {
		t.Fatalf("chunk join wrong: %+v", lostFull)
	}

	out, err := g.LLMCalls(ctx, web.LLMCallFilter{Stage: "battle"})
	testkit.Must(t, err)
	rows := out.(map[string]any)["calls"].([]postgres.LLMCallRow)
	if len(rows) != 1 || rows[0].Model != "m" {
		t.Fatalf("list wrong: %+v", rows)
	}
	rawFull, err := g.LLMCall(ctx, rec.AttemptID)
	testkit.Must(t, err)
	full := rawFull.(postgres.LLMCallFull)
	if !strings.Contains(full.RequestBody, "[redacted]") {
		t.Fatalf("stored body not redacted: %s", full.RequestBody)
	}
	if strings.Contains(full.RequestBody, "secret") {
		t.Fatalf("credential stored: %s", full.RequestBody)
	}
}

func waitFor(t *testing.T, name string, ok func() bool) {
	t.Helper()
	for i := 0; i < 50; i++ {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: condition not met", name)
}

// The full end-to-end path for an oversized body: engine publishes a record
// split by SplitRecord over the real NATS subject, ServeLLMLog stores the
// head and every part, and g.LLMCall reassembles the body byte for byte.
// The body mixes Cyrillic, JSON quotes, HTML-escaping characters and a
// distinctive ending, exceeding 1 MB raw — more than the old raw-byte split
// budget once escaping is counted. A repeat begin after the finish must not
// overwrite the outcome, and a lost part must surface as incomplete.
func TestLLMLogOversizedBodiesEndToEnd(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	b, serverURL := aclServerGame(t)
	g, err := New(db, b, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	go g.ServeLLMLog(ctx)
	time.Sleep(200 * time.Millisecond)

	engineConn, err := bus.Connect(ctx, "engine", serverURL, "engine", "epw")
	if err != nil {
		t.Fatal(err)
	}
	defer engineConn.NC.Close()

	publish := func(payloads []any) {
		t.Helper()
		for _, p := range payloads {
			raw, err := json.Marshal(p)
			testkit.Must(t, err)
			if len(raw) > 700<<10 {
				t.Fatalf("encoded payload over the broker limit: %d", len(raw))
			}
			testkit.Must(t, engineConn.NC.Publish(bus.LLMLogSubject, raw))
		}
		testkit.Must(t, engineConn.NC.Flush())
	}

	// Cyrillic + quotes + < > &: escaping widens the encoded size far above
	// the raw length, which is exactly what the old split got wrong.
	request := `{"messages":[{"role":"user","content":"` +
		strings.Repeat(`Жёсткий <запрос> & "кавычки" — `, 40*1024) + `КОНЕЦ-ЗАПРОСА"}]}`
	if len(request) < 1<<20 {
		t.Fatalf("fixture too small: %d", len(request))
	}
	start := time.Now().Add(-time.Minute)
	fin := start.Add(2 * time.Second)
	rec := llmlog.Record{
		AttemptID: "22222222-2222-2222-2222-222222222222", StartedAt: start, FinishedAt: &fin,
		Model: "m", Stage: "answer", Status: "ok",
		RequestBody: request, TokensIn: 3, TokensOut: 1, DurationMS: 2000,
	}
	payloads, err := llmlog.SplitRecord(rec)
	testkit.Must(t, err)
	if len(payloads) < 3 { // head + at least two request parts
		t.Fatalf("oversized record not split: %d payloads", len(payloads))
	}
	publish(payloads)
	waitFor(t, "head stored", func() bool {
		var n int
		if err := db.QueryRow(ctx, `select count(*) from llm_call where attempt_id=$1`, rec.AttemptID).Scan(&n); err != nil {
			return false
		}
		return n == 1
	})
	waitFor(t, "all parts stored", func() bool {
		var want, got int
		if err := db.QueryRow(ctx, `select request_parts from llm_call where attempt_id=$1`, rec.AttemptID).Scan(&want); err != nil {
			return false
		}
		if err := db.QueryRow(ctx, `select count(*) from llm_call_part where attempt_id=$1 and field=$2`,
			rec.AttemptID, llmlog.FieldRequest).Scan(&got); err != nil {
			return false
		}
		return want > 0 && got == want
	})

	// A repeated begin after the finish never overrides the outcome.
	begin := rec
	begin.FinishedAt, begin.Status, begin.TokensOut = nil, "incomplete", 0
	begin.RequestBody = "" // oversized heads always travel split
	publish([]any{begin})
	waitFor(t, "repeat begin ignored", func() bool {
		var st string
		if err := db.QueryRow(ctx, `select status from llm_call where attempt_id=$1`, rec.AttemptID).Scan(&st); err != nil {
			return false
		}
		return st == "ok"
	})

	full, err := g.LLMCall(ctx, rec.AttemptID)
	testkit.Must(t, err)
	got := full.(postgres.LLMCallFull)
	if got.RequestBody != request {
		t.Fatalf("reassembled request differs: len=%d (want %d), ends=%q",
			len(got.RequestBody), len(request), tail20(got.RequestBody))
	}
	if got.Status != "ok" {
		t.Fatalf("status corrupted: %s (%s)", got.Status, got.Error)
	}

	// A lost part is a corruption: the record reports incomplete instead of
	// silently showing truncated text.
	lost := rec
	lost.AttemptID = "33333333-3333-3333-3333-333333333333"
	lostPayloads, err := llmlog.SplitRecord(lost)
	testkit.Must(t, err)
	var dropped bool
	var reduced []any
	for _, p := range lostPayloads {
		if c, ok := p.(llmlog.Chunk); ok && c.Field == llmlog.FieldRequest && c.Part == 2 {
			dropped = true // simulate the broker/consumer losing one part
			continue
		}
		reduced = append(reduced, p)
	}
	if !dropped {
		t.Fatal("fixture has no second part to drop")
	}
	publish(reduced)
	waitFor(t, "lost record stored", func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from llm_call where attempt_id=$1`, lost.AttemptID).Scan(&n)
		return n == 1
	})
	time.Sleep(200 * time.Millisecond) // let the consumer settle before reading
	fullLost, err := g.LLMCall(ctx, lost.AttemptID)
	testkit.Must(t, err)
	gotLost := fullLost.(postgres.LLMCallFull)
	if gotLost.Status != "incomplete" {
		t.Fatalf("lost part not surfaced: status=%s", gotLost.Status)
	}
	if gotLost.Error == "" || !strings.Contains(gotLost.Error, "неполное") {
		t.Fatalf("no corruption message: %q", gotLost.Error)
	}
	if gotLost.RequestBody == request {
		t.Fatal("truncated body presented as complete")
	}
}

func tail20(s string) string {
	if len(s) <= 20 {
		return s
	}
	return s[len(s)-20:]
}

// The JetStream journal transport under the production ACL: entries published
// before the receiver even starts are kept by the broker, delivered once the
// consumer runs, stored exactly once and delivered after the receiver
// restarts. Redelivery and a restart must not create duplicates.
func TestLLMLogWorkqueueSurvivesReceiverRestart(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	b, serverURL := aclServerGame(t)
	g, err := New(db, b, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	// The stream and the durable consumer exist (Bus.Setup), but no receiver
	// is running yet.

	engineConn, err := bus.Connect(ctx, "engine", serverURL, "engine", "epw")
	if err != nil {
		t.Fatal(err)
	}
	defer engineConn.NC.Close()

	publish := func(payloads []any) {
		t.Helper()
		for _, p := range payloads {
			raw, err := json.Marshal(p)
			testkit.Must(t, err)
			if len(raw) > 700<<10 {
				t.Fatalf("encoded payload over the broker limit: %d", len(raw))
			}
			testkit.Must(t, engineConn.NC.Publish(bus.LLMLogSubject, raw))
		}
		testkit.Must(t, engineConn.NC.Flush())
	}
	partCount := func(attempt string, field string) int {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from llm_call_part where attempt_id=$1 and field=$2`,
			attempt, field).Scan(&n)
		return n
	}

	start := time.Now().Add(-time.Minute)
	fin := start.Add(2 * time.Second)
	early := llmlog.Record{
		AttemptID: "44444444-4444-4444-4444-444444444444", StartedAt: start, FinishedAt: &fin,
		Model: "m", Stage: "battle", Status: "ok",
		RequestBody: `{"q":"` + strings.Repeat("Ж", 800*1024) + `КОНЕЦ-РАННИЙ"}`,
	}
	earlyPayloads, err := llmlog.SplitRecord(early)
	testkit.Must(t, err)
	publish(earlyPayloads)

	// Nothing is consumed yet: the receiver has not started.
	if partCount(early.AttemptID, llmlog.FieldRequest) != 0 {
		t.Fatal("stored without a live receiver")
	}
	// The consumer starts only now and must drain everything kept in the
	// stream during the downtime.
	ctx1, cancel1 := context.WithCancel(ctx)
	go g.ServeLLMLog(ctx1)
	waitFor(t, "early record stored", func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from llm_call where attempt_id=$1`, early.AttemptID).Scan(&n)
		return n == 1
	})
	waitFor(t, "early parts stored", func() bool {
		var want int
		if err := db.QueryRow(ctx, `select request_parts from llm_call where attempt_id=$1`, early.AttemptID).Scan(&want); err != nil {
			return false
		}
		return want > 0 && partCount(early.AttemptID, llmlog.FieldRequest) == want
	})

	// Receiver restart: stop the consumer, publish more while it is down,
	// then run a fresh receiver.
	cancel1()
	time.Sleep(200 * time.Millisecond)
	late := llmlog.Record{
		AttemptID: "55555555-5555-5555-5555-555555555555", StartedAt: start, FinishedAt: &fin,
		Model: "m", Stage: "battle", Status: "ok",
		RequestBody:  `{"q":"поздняя-запись-КОНЕЦ"}`,
		ResponseBody: `{"r":"` + strings.Repeat("Я", 800*1024) + `КОНЕЦ-ОТВЕТА"}`,
	}
	latePayloads, err := llmlog.SplitRecord(late)
	testkit.Must(t, err)
	publish(latePayloads)
	time.Sleep(200 * time.Millisecond)
	if n := func() int {
		var c int
		_ = db.QueryRow(ctx, `select count(*) from llm_call where attempt_id=$1`, late.AttemptID).Scan(&c)
		return c
	}(); n != 0 {
		t.Fatal("stored while the receiver was down")
	}

	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	go g.ServeLLMLog(ctx2)
	waitFor(t, "late record stored after restart", func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from llm_call where attempt_id=$1`, late.AttemptID).Scan(&n)
		return n == 1
	})

	// A redelivery of the same payloads must not create duplicates.
	publish(earlyPayloads)
	time.Sleep(300 * time.Millisecond)
	var attempts, earlyRows int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from llm_call where attempt_id=$1`, early.AttemptID).Scan(&earlyRows))
	testkit.Must(t, db.QueryRow(ctx, `select count(distinct attempt_id) from llm_call`).Scan(&attempts))
	if earlyRows != 1 || attempts != 2 {
		t.Fatalf("duplicates after redelivery: rows=%d attempts=%d", earlyRows, attempts)
	}

	// The stored bodies are byte-exact, including the late response that
	// traveled as chunks: the full record is reassembled through the API.
	rawLate, err := g.LLMCall(ctx, late.AttemptID)
	testkit.Must(t, err)
	lateFull := rawLate.(postgres.LLMCallFull)
	if lateFull.RequestBody != late.RequestBody {
		t.Fatalf("late request body differs: len=%d ends=%q", len(lateFull.RequestBody), tail20(lateFull.RequestBody))
	}
	if lateFull.ResponseBody != late.ResponseBody {
		t.Fatalf("late response body differs: len=%d ends=%q", len(lateFull.ResponseBody), tail20(lateFull.ResponseBody))
	}
	full, err := g.LLMCall(ctx, early.AttemptID)
	testkit.Must(t, err)
	got := full.(postgres.LLMCallFull)
	if got.RequestBody != early.RequestBody {
		t.Fatalf("early body differs: len=%d ends=%q", len(got.RequestBody), tail20(got.RequestBody))
	}
}
