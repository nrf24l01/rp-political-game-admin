package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/config"
)

// capturingProvider embeds the shared stubProvider and overrides only the
// methods under test, recording every call so the tests assert on the real
// HTTP router's behaviour (auth, CSRF, filter propagation), not on stubs.
type capturingProvider struct {
	*stubProvider

	mu          sync.Mutex
	actionReqs  []EventActionRequest
	actionHosts []int64
	eventFilter *EventFilter
	llmFilter   *LLMCallFilter
	llmDetailID string
}

func (p *capturingProvider) Events(ctx context.Context, f EventFilter) (any, error) {
	p.mu.Lock()
	p.eventFilter = &f
	p.mu.Unlock()
	return p.stubProvider.Events(ctx, f)
}

func (p *capturingProvider) EventAction(ctx context.Context, req EventActionRequest) (any, error) {
	p.mu.Lock()
	p.actionReqs = append(p.actionReqs, req)
	p.actionHosts = append(p.actionHosts, HostFrom(ctx))
	p.mu.Unlock()
	return map[string]bool{"ok": true}, nil
}

func (p *capturingProvider) LLMCalls(ctx context.Context, f LLMCallFilter) (any, error) {
	p.mu.Lock()
	p.llmFilter = &f
	p.mu.Unlock()
	return p.stubProvider.LLMCalls(ctx, f)
}

func (p *capturingProvider) LLMCall(ctx context.Context, id string) (any, error) {
	p.mu.Lock()
	p.llmDetailID = id
	p.mu.Unlock()
	return p.stubProvider.LLMCall(ctx, id)
}

func newCaptureServer(t *testing.T) (*Server, *capturingProvider) {
	t.Helper()
	p := &capturingProvider{stubProvider: &stubProvider{}}
	cfg := config.Game{WebEnabled: true, WebLogin: "host", WebPassword: "s3cret",
		WebAddr: "127.0.0.1:0", WebSessionTTL: time.Hour, Admin: 777}
	return New(Options{Cfg: cfg, Provider: p}), p
}

func TestWebAgentActions(t *testing.T) {
	s, p := newCaptureServer(t)
	body := func(v any) *bytes.Reader {
		b, _ := json.Marshal(v)
		return bytes.NewReader(b)
	}

	// 1. No session cookie: the action must be rejected before reaching the
	// provider, with no mutation recorded.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/events/action", body(map[string]any{
		"action": "delete", "msg_id": -77, "version": 5}))
	s.ServeHTTPLite(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated action: got %d, want 401", rec.Code)
	}
	if reqs, _ := p.actionSnapshot(t); len(reqs) != 0 {
		t.Fatalf("action executed without cookie: %d calls", len(reqs))
	}

	// 2. Session cookie without CSRF token: still forbidden.
	cookie, _ := login(t, s)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/events/action", body(map[string]any{
		"action": "delete", "msg_id": -77, "version": 5}))
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("action without CSRF: got %d, want 403", rec.Code)
	}
	if reqs, _ := p.actionSnapshot(t); len(reqs) != 0 {
		t.Fatalf("action executed without CSRF: %d calls", len(reqs))
	}

	// 3. Authenticated + CSRF: the router must deliver the acting host id
	// (from the session's account binding) and the full action payload to
	// the provider.
	cookie, csrf := login(t, s)
	want := EventActionRequest{Action: "edit", MsgID: -77, Rev: 2, Version: 5,
		Day: "1936-05-01", Body: "исправленный текст"}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/events/action", body(want))
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	s.ServeHTTPLite(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid action: got %d: %s", rec.Code, rec.Body.String())
	}
	reqs, hosts := p.actionSnapshot(t)
	if len(reqs) != 1 {
		t.Fatalf("want exactly one action call, got %d", len(reqs))
	}
	if got := reqs[0]; got != want {
		t.Fatalf("handler received %+v, want %+v", got, want)
	}
	if host := hosts[0]; host != 777 {
		t.Fatalf("acting host id: got %d, want 777", host)
	}

	// 4. GET /api/events must propagate the msg_id deep-link filter.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/events?msg_id=-77", nil)
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("events list: got %d", rec.Code)
	}
	if f := p.eventSnapshot(t); f == nil || f.MsgID != -77 {
		t.Fatalf("events filter not propagated: %+v", f)
	}

	// 5. GET /api/llmcalls must propagate trace_id.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/llmcalls?trace_id=trace-9", nil)
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("llmcalls list: got %d", rec.Code)
	}
	if f := p.llmSnapshot(t); f == nil || f.TraceID != "trace-9" {
		t.Fatalf("llmcalls filter not propagated: %+v", f)
	}

	// 6. LLM call details stay behind auth: no cookie, no record.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/llmcalls/abc", nil)
	s.ServeHTTPLite(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("llm detail unauthenticated: got %d, want 401", rec.Code)
	}
	if id := p.llmDetailSnapshot(t); id != "" {
		t.Fatalf("llm detail served without auth: %q", id)
	}
}

// actionSnapshot returns the recorded action calls under the lock; the
// provider itself is never copied (it owns a mutex).
func (p *capturingProvider) actionSnapshot(t *testing.T) ([]EventActionRequest, []int64) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.actionReqs, p.actionHosts
}

func (p *capturingProvider) eventSnapshot(t *testing.T) *EventFilter {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.eventFilter
}

func (p *capturingProvider) llmSnapshot(t *testing.T) *LLMCallFilter {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.llmFilter
}

func (p *capturingProvider) llmDetailSnapshot(t *testing.T) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.llmDetailID
}
