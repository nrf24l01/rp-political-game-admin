//go:build integration

package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// The journal records every actual HTTP attempt with full bodies, redacted
// credentials, error and timeout outcomes — on a real test provider.
func TestJournalRecordsAttempts(t *testing.T) {
	metrics.WithStage(context.Background(), "journal_battle")
	var (
		mu      sync.Mutex
		records []llmlog.Record
	)
	sink := func(_ context.Context, v any) {
		mu.Lock()
		if r, ok := v.(llmlog.Record); ok {
			records = append(records, r)
		}
		mu.Unlock()
	}
	var calls int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad key"}`))
			return
		}
		calls++
		switch calls {
		case 1:
			// Success.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		case 2:
			// Provider error with a body.
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
		default:
			// Hang: the client timeout must surface as an error attempt.
			time.Sleep(2 * time.Second)
		}
	}))
	defer s.Close()
	m, err := NewConfigured(s.URL+"/v1", "test-key", "game-test", 300*time.Millisecond, "", 0, 0, sink)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metrics.WithStage(context.Background(), "journal_battle")

	// 1. Success attempt.
	if _, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("hi")}, nil); err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	// 2. Rate limited attempt.
	if _, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("hi")}, nil); err == nil {
		t.Fatal("rate limit must fail")
	}
	// 3. Timeout attempt.
	if _, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("hi")}, nil); err == nil {
		t.Fatal("timeout must fail")
	}

	mu.Lock()
	defer mu.Unlock()
	// Every attempt yields a start record (incomplete) and a finish record:
	// six rows for three HTTP attempts.
	var finished []llmlog.Record
	for _, r := range records {
		if r.FinishedAt != nil {
			finished = append(finished, r)
		}
	}
	if len(finished) != 3 {
		t.Fatalf("expected 3 finished records, got %d", len(finished))
	}
	if finished[0].Status != "ok" || finished[0].HTTPStatus != 200 {
		t.Fatalf("first record wrong: %+v", finished[0])
	}
	if !strings.Contains(finished[0].RequestBody, `"model"`) || !strings.Contains(finished[0].ResponseBody, `"ok"`) {
		t.Fatalf("bodies missing: %+v", finished[0])
	}
	if finished[1].Status != "error" || finished[1].HTTPStatus != 429 || !strings.Contains(finished[1].ResponseBody, "rate limited") {
		t.Fatalf("error record wrong: %+v", finished[1])
	}
	if finished[2].Status != "timeout" || !strings.Contains(finished[2].Error, "deadline exceeded") {
		t.Fatalf("timeout record wrong: %+v", finished[2])
	}
	// Start records stay incomplete with their own ids.
	starts := 0
	for _, r := range records {
		if r.Status == "incomplete" {
			starts++
		}
	}
	if starts != 3 {
		t.Fatalf("expected 3 incomplete start records, got %d", starts)
	}
	// Every record is redacted and carries model, stage and attempt id.
	for _, r := range records {
		if strings.Contains(strings.ToLower(r.RequestBody), "authorization") ||
			strings.Contains(strings.ToLower(r.ResponseBody), "authorization") {
			t.Fatalf("credential material leaked: %+v", r)
		}
		if r.Model != "game-test" || r.AttemptID == "" {
			t.Fatalf("record incomplete: %+v", r)
		}
	}
	var _ = json.Marshal
}

// An oversized response (>1 MB) is journaled whole — ending included — via
// chunked parts, while the caller receives the full body unclipped.
func TestJournalOversizedBodyChunked(t *testing.T) {
	var (
		mu      sync.Mutex
		records []llmlog.Record
		chunks  []llmlog.Chunk
	)
	sink := func(_ context.Context, v any) {
		mu.Lock()
		defer mu.Unlock()
		switch r := v.(type) {
		case llmlog.Record:
			records = append(records, r)
		case llmlog.Chunk:
			chunks = append(chunks, r)
		}
	}
	big := `{"choices":[{"message":{"role":"assistant","content":"` + strings.Repeat("Х", 1100*1024) + `END-MARKER"}}],"usage":{"prompt_tokens":7,"completion_tokens":1100,"cost":0.5}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(big))
	}))
	defer s.Close()
	m, err := NewConfigured(s.URL+"/v1", "test-key", "game-test", 30*time.Second, "", 0, 0, sink)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metrics.WithStage(context.Background(), "journal_battle")
	out, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("hi")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	content := string(out.Content)
	// The client receives the full body: the ending is intact.
	if !strings.HasSuffix(content, "END-MARKER") || len(content) < 1100*1024 {
		t.Fatalf("client response distorted: len=%d suffix=%q", len(content), tail(content, 20))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(records) != 2 || records[1].Status != "ok" {
		t.Fatalf("records wrong: %d", len(records))
	}
	fin := records[1]
	// Tokens and cost are parsed from the response envelope.
	if fin.TokensIn != 7 || fin.TokensOut != 1100 || fin.CostUSD == nil || *fin.CostUSD != 0.5 {
		t.Fatalf("usage missing: %+v", fin)
	}
	// The engine sink splits oversized bodies into parts; reassembly keeps
	// the ending. The metadata record itself stays under the message limit.
	payloads, err := llmlog.SplitRecord(fin)
	if err != nil {
		t.Fatal(err)
	}
	if len(payloads) < 2 {
		t.Fatalf("oversized record not split: %d payloads", len(payloads))
	}
	if meta, ok := payloads[0].(llmlog.Record); !ok || meta.ResponseBody != "" {
		t.Fatalf("metadata record carries the oversized body")
	}
	var reqParts, respParts []llmlog.Chunk
	for _, payload := range payloads {
		if c, ok := payload.(llmlog.Chunk); ok {
			if c.Field == llmlog.FieldResponse {
				respParts = append(respParts, c)
			} else {
				reqParts = append(reqParts, c)
			}
		}
	}
	joined, jerr := llmlog.JoinChunks(respParts)
	if jerr != nil {
		t.Fatal(jerr)
	}
	if !strings.Contains(joined, "END-MARKER") || len(joined) < 1100*1024 {
		t.Fatalf("chunked body lost content: len=%d", len(joined))
	}
	_ = reqParts
	// Chunks are idempotent: parts are unique per position.
	seen := map[int]bool{}
	for _, c := range respParts {
		if seen[c.Part] {
			t.Fatalf("duplicate part %d", c.Part)
		}
		seen[c.Part] = true
	}
}

// A large HTTP error body (>8192) is journaled whole.
func TestJournalLargeErrorBody(t *testing.T) {
	var (
		mu      sync.Mutex
		records []llmlog.Record
	)
	sink := func(_ context.Context, v any) {
		mu.Lock()
		defer mu.Unlock()
		if r, ok := v.(llmlog.Record); ok {
			records = append(records, r)
		}
	}
	errBody := `{"error":"` + strings.Repeat("Ж", 20000) + `TAIL"}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(errBody))
	}))
	defer s.Close()
	m, err := NewConfigured(s.URL+"/v1", "test-key", "game-test", 5*time.Second, "", 0, 0, sink)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = m.Generate(metrics.WithStage(context.Background(), "journal_answer"), []*schema.Message{schema.UserMessage("hi")}, nil)
	mu.Lock()
	defer mu.Unlock()
	var fin *llmlog.Record
	for i := range records {
		if records[i].FinishedAt != nil {
			fin = &records[i]
		}
	}
	if fin == nil {
		t.Fatal("no finish record")
	}
	if fin.HTTPStatus != 429 || len(fin.ResponseBody) < 20000 || !strings.Contains(fin.ResponseBody, "TAIL") {
		t.Fatalf("large error body truncated: %d", len(fin.ResponseBody))
	}
	if fin.Error != "rate limited" {
		t.Fatalf("error reason wrong: %q", fin.Error)
	}
}

// A timeout attempt is journaled with the timeout disposition and no tokens.
func TestJournalTimeoutAttempt(t *testing.T) {
	var (
		mu      sync.Mutex
		records []llmlog.Record
	)
	sink := func(_ context.Context, v any) {
		mu.Lock()
		defer mu.Unlock()
		if r, ok := v.(llmlog.Record); ok {
			records = append(records, r)
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
	}))
	defer s.Close()
	m, err := NewConfigured(s.URL+"/v1", "test-key", "game-test", 200*time.Millisecond, "", 0, 0, sink)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = m.Generate(metrics.WithStage(context.Background(), "journal_review"), []*schema.Message{schema.UserMessage("hi")}, nil)
	mu.Lock()
	defer mu.Unlock()
	var fin *llmlog.Record
	for i := range records {
		if records[i].FinishedAt != nil {
			fin = &records[i]
		}
	}
	if fin == nil || fin.Status != "timeout" || fin.Error != "deadline exceeded" || fin.HTTPStatus != 0 {
		t.Fatalf("timeout record wrong: %+v", fin)
	}
	if fin.TokensIn != 0 || fin.TokensOut != 0 || fin.CostUSD != nil {
		t.Fatalf("timeout tokens wrong: %+v", fin)
	}
}

// The literal API key value is redacted from response bodies even when no
// labeled key surrounds it.
func TestJournalLiteralKeyRedacted(t *testing.T) {
	key := "sk-literal-secret-value-1234567890"
	var (
		mu      sync.Mutex
		records []llmlog.Record
	)
	sink := func(_ context.Context, v any) {
		mu.Lock()
		defer mu.Unlock()
		if r, ok := v.(llmlog.Record); ok {
			records = append(records, r)
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The provider echoes the credential back in an error.
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"invalid key ` + key + `"}`))
	}))
	defer s.Close()
	m, err := NewConfigured(s.URL+"/v1", key, "game-test", 5*time.Second, "", 0, 0, sink)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = m.Generate(metrics.WithStage(context.Background(), "journal_battle"), []*schema.Message{schema.UserMessage("hi")}, nil)
	mu.Lock()
	defer mu.Unlock()
	var fin *llmlog.Record
	for i := range records {
		if records[i].FinishedAt != nil {
			fin = &records[i]
		}
	}
	if fin == nil {
		t.Fatal("no finish record")
	}
	if strings.Contains(fin.ResponseBody, key) {
		t.Fatalf("literal key leaked: %s", fin.ResponseBody)
	}
	if !strings.Contains(fin.ResponseBody, "[redacted]") {
		t.Fatalf("redaction marker missing: %s", fin.ResponseBody)
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
