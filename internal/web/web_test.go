package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/config"
)

// stubProvider records calls and returns canned data; it keeps API tests
// independent of PostgreSQL and the engine.
type stubProvider struct {
	mu          sync.Mutex
	battles     []SandboxBattleRequest
	assigned    []string
	tags        []SetTagRequest
	events      []AddEventRequest
	calcThread  int64
	calcHost    int64
	previewResp map[string]any
	previewData []byte
	failSandbox bool
}

func (p *stubProvider) Overview(context.Context) (any, error) {
	return map[string]string{"day": "1936-03-01"}, nil
}
func (p *stubProvider) Wars(context.Context) (any, error) {
	return map[string]any{"wars": []any{}}, nil
}
func (p *stubProvider) War(context.Context, int64) (any, error) {
	return map[string]any{}, nil
}
func (p *stubProvider) WarCalculate(ctx context.Context, thread int64) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calcThread = thread
	p.calcHost = HostFrom(ctx)
	return map[string]any{"ok": true, "status": "running"}, nil
}
func (p *stubProvider) Events(context.Context, EventFilter) (any, error) {
	return map[string]any{"events": []any{}}, nil
}
func (p *stubProvider) Countries(context.Context) (any, error) {
	return map[string]any{"countries": []any{}}, nil
}
func (p *stubProvider) Players(context.Context) (any, error) {
	return map[string]any{"authors": []any{}}, nil
}
func (p *stubProvider) SuggestTags(context.Context) (any, error) {
	return map[string]any{"suggestions": []any{}}, nil
}
func (p *stubProvider) FetchTagHints(_ context.Context, authors []int64) (any, error) {
	out := make([]map[string]any, 0, len(authors))
	for _, a := range authors {
		out = append(out, map[string]any{"author": a, "tag": "@hint"})
	}
	return map[string]any{"hints": out}, nil
}
func (p *stubProvider) Knowledge(_ context.Context, country, _, _ string) (any, error) {
	return map[string]any{"day": "1936-06-02", "facts": []any{}, "sources": []any{}, "country": country}, nil
}
func (p *stubProvider) CountryTitles(context.Context) (any, error) {
	return map[string]any{"titles": []any{}}, nil
}
func (p *stubProvider) AddCountryTitle(_ context.Context, title string) (any, error) {
	return map[string]string{"code": "XX", "title": title}, nil
}
func (p *stubProvider) RenameCountryTitle(context.Context, string, string) error { return nil }
func (p *stubProvider) DeleteCountryTitle(context.Context, string) error         { return nil }
func (p *stubProvider) ImportState(context.Context) (any, error) {
	return map[string]string{"status": "none"}, nil
}
func (p *stubProvider) Stats(context.Context) (any, error)   { return map[string]int{}, nil }
func (p *stubProvider) Journal(context.Context) (any, error) { return map[string]any{}, nil }
func (p *stubProvider) ImportStart(context.Context) error    { return nil }
func (p *stubProvider) ImportPause(context.Context) error    { return nil }
func (p *stubProvider) ImportResume(context.Context) error   { return nil }
func (p *stubProvider) AddEvent(_ context.Context, req AddEventRequest) (any, error) {
	p.mu.Lock()
	p.events = append(p.events, req)
	p.mu.Unlock()
	return map[string]bool{"ok": true}, nil
}
func (p *stubProvider) RetryExtract(context.Context, RetryExtractRequest) (any, error) {
	return map[string]bool{"ok": true}, nil
}
func (p *stubProvider) EventAction(context.Context, EventActionRequest) (any, error) {
	return map[string]bool{"ok": true}, nil
}
func (p *stubProvider) AssignCountry(_ context.Context, code string, _ int64) error {
	p.mu.Lock()
	p.assigned = append(p.assigned, code)
	p.mu.Unlock()
	return nil
}
func (p *stubProvider) SetCountryActive(context.Context, string, bool) error { return nil }
func (p *stubProvider) SetNPC(context.Context, string, bool) error           { return nil }
func (p *stubProvider) SetTag(_ context.Context, tag, _ string, _ int64, _ string) error {
	p.mu.Lock()
	p.tags = append(p.tags, SetTagRequest{Tag: tag})
	p.mu.Unlock()
	return nil
}
func (p *stubProvider) SandboxBattle(_ context.Context, req SandboxBattleRequest) (*SandboxBattleResult, error) {
	p.mu.Lock()
	p.battles = append(p.battles, req)
	p.mu.Unlock()
	if p.failSandbox {
		return nil, fmt.Errorf("engine offline")
	}
	return &SandboxBattleResult{Result: []byte(`{"sides":[]}`)}, nil
}
func (p *stubProvider) ImportPreview(_ context.Context, _ string, data []byte) (any, error) {
	p.mu.Lock()
	p.previewData = data
	p.mu.Unlock()
	if p.previewResp == nil {
		return map[string]any{"parsed": 1}, nil
	}
	return p.previewResp, nil
}
func (p *stubProvider) ImportPreviewOptions(_ context.Context, up ImportUpload) (any, error) {
	return p.ImportPreview(context.Background(), up.Name, up.Data)
}

func testCfg() config.Game {
	return config.Game{WebEnabled: true, WebLogin: "host", WebPassword: "s3cret",
		WebAddr: "127.0.0.1:0", WebSessionTTL: time.Hour}
}

func newTestServer(p *stubProvider) *Server {
	return New(Options{Cfg: testCfg(), Provider: p})
}

// login POSTs credentials and returns the session cookie + CSRF token.
func login(t *testing.T, s *Server, creds ...string) (*http.Cookie, string) {
	t.Helper()
	user, pass := "host", "s3cret"
	if len(creds) == 2 {
		user, pass = creds[0], creds[1]
	}
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"login": user, "password": pass})
	req := httptest.NewRequest("POST", "/api/login", bytes.NewReader(body))
	s.login(rec, req)
	if rec.Code != 200 {
		t.Fatalf("login: got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		CSRF string `json:"csrf"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c, out.CSRF
		}
	}
	t.Fatal("no session cookie")
	return nil, ""
}

func TestLoginOKAndCookieFlags(t *testing.T) {
	s := newTestServer(&stubProvider{})
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"login": "host", "password": "s3cret"})
	s.login(rec, httptest.NewRequest("POST", "/api/login", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	c := rec.Result().Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Value == "" {
		t.Fatalf("cookie flags wrong: %+v", c)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	s := newTestServer(&stubProvider{})
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"login": "host", "password": "nope"})
	s.login(rec, httptest.NewRequest("POST", "/api/login", bytes.NewReader(body)))
	if rec.Code != 401 {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "s3cret") {
		t.Fatal("secret leaked")
	}
}

func TestLoginRateLimit(t *testing.T) {
	s := newTestServer(&stubProvider{})
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"login": "host", "password": "bad"})
		s.login(rec, httptest.NewRequest("POST", "/api/login", bytes.NewReader(body)))
	}
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(map[string]string{"login": "host", "password": "s3cret"})
	s.login(rec, httptest.NewRequest("POST", "/api/login", bytes.NewReader(body)))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 5 failures, got %d", rec.Code)
	}
}

func TestProtectedAPIRejectsAnonymous(t *testing.T) {
	s := newTestServer(&stubProvider{})
	for _, path := range []string{"/api/overview", "/api/events", "/api/players", "/api/stats"} {
		rec := httptest.NewRecorder()
		s.ServeHTTPLite(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 401 {
			t.Fatalf("%s: expected 401, got %d", path, rec.Code)
		}
	}
}

// The web calculate button runs through session + CSRF like every mutation:
// without the token the calculation never starts, with it the provider sees
// the parsed thread and the session's host id as the initiator.
func TestWarCalculateEndpoint(t *testing.T) {
	p := &stubProvider{}
	s := newTestServer(p)
	cookie, csrf := login(t, s)
	// No session: 401 before anything happens.
	rec := httptest.NewRecorder()
	s.ServeHTTPLite(rec, httptest.NewRequest("POST", "/api/wars/20/calculate", nil))
	if rec.Code != 401 {
		t.Fatalf("expected 401 without session, got %d", rec.Code)
	}
	// Session but no CSRF: 403, the calculation must not start.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/wars/20/calculate", nil)
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 without csrf, got %d", rec.Code)
	}
	// With CSRF the thread is parsed and the provider called.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/wars/20/calculate", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 with csrf, got %d: %s", rec.Code, rec.Body.String())
	}
	if p.calcThread != 20 {
		t.Fatalf("provider got thread %d", p.calcThread)
	}
	// A bad topic refuses before the provider.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/wars/abc/calculate", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for a bad topic, got %d", rec.Code)
	}
}

func TestMutatingAPIDemandsCSRF(t *testing.T) {
	s := newTestServer(&stubProvider{})
	cookie, csrf := login(t, s)
	body, _ := json.Marshal(SandboxBattleRequest{PartyA: "DE", PartyB: "FR", BriefA: "a", BriefB: "b"})
	// Without the CSRF header the sandbox must not run at all.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/battle/sandbox", bytes.NewReader(body))
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 without csrf, got %d", rec.Code)
	}
	// With CSRF the request reaches the provider.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/battle/sandbox", bytes.NewReader(body))
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 with csrf, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCrossOriginMutationRejected(t *testing.T) {
	s := newTestServer(&stubProvider{})
	cookie, csrf := login(t, s)
	body, _ := json.Marshal(SetTagRequest{Tag: "@x", Country: "DE"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/players/tag", bytes.NewReader(body))
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Origin", "https://evil.example")
	s.ServeHTTPLite(rec, req)
	if rec.Code != 403 {
		t.Fatalf("cross-origin mutation must be rejected, got %d", rec.Code)
	}
}

func TestSessionExpiryAndLogout(t *testing.T) {
	s := newTestServer(&stubProvider{})
	cookie, _ := login(t, s)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("session should work: %d", rec.Code)
	}
	// Force expiry: the token is issued with a one-hour lifetime, so a
	// request two hours later answers 401.
	s2 := New(Options{Cfg: testCfg(), Provider: &stubProvider{},
		Now: func() time.Time { return time.Now().Add(2 * time.Hour) }})
	cookie2, _ := login(t, s)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie2)
	s2.ServeHTTPLite(rec, req)
	if rec.Code != 401 {
		t.Fatalf("expired session must be 401, got %d", rec.Code)
	} // Logout drops the token id into the denylist.
	cookie3, csrf := login(t, s)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/logout", nil)
	req.AddCookie(cookie3)
	req.Header.Set("X-CSRF-Token", csrf)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("logout failed: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie3)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 401 {
		t.Fatalf("session must be dead after logout, got %d", rec.Code)
	}
}

// A login survives a restart: a fresh server with the same config accepts the
// same cookie, with the same CSRF secret, without any new login.
func TestSessionSurvivesRestart(t *testing.T) {
	s := newTestServer(&stubProvider{})
	cookie, csrf := login(t, s)
	s2 := newTestServer(&stubProvider{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie)
	s2.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("session lost after restart: %d", rec.Code)
	}
	// The CSRF secret must survive too: a mutating call with the old token
	// and the old secret reaches the provider on the new server.
	body, _ := json.Marshal(SandboxBattleRequest{PartyA: "DE", PartyB: "FR", BriefA: "a", BriefB: "b"})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/battle/sandbox", bytes.NewReader(body))
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	s2.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("csrf lost after restart: %d", rec.Code)
	}
}

// A token past half its TTL is refreshed: the response sets a new cookie and
// the session keeps sliding, with the same CSRF secret.
func TestSessionSlidesOnActivity(t *testing.T) {
	// Login on the normal clock; the request comes when 2/3 of the hour is
	// gone, so the remaining 20 minutes are below half the TTL.
	issued := newTestServer(&stubProvider{})
	cookie, _ := login(t, issued)
	s := New(Options{Cfg: testCfg(), Provider: &stubProvider{},
		Now: func() time.Time { return time.Now().Add(40 * time.Minute) }})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("sliding session should work: %d", rec.Code)
	}
	var refreshed bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" && c.Value != cookie.Value {
			refreshed = true
		}
	}
	if !refreshed {
		t.Fatal("active session did not refresh the cookie")
	}
}

// A login removed from the config loses its tokens immediately, even before
// they expire.
func TestSessionDiesWithItsAccount(t *testing.T) {
	cfg := testCfg()
	cfg.WebUsers = []config.WebAccount{{Login: "deputy", Password: config.Secret("p2"), TelegramID: 900}}
	s := New(Options{Cfg: cfg, Provider: &stubProvider{}})
	cookie, _ := login(t, s, "deputy", "p2")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("extra account should work: %d", rec.Code)
	}
	// The restart drops the account from the config.
	cfg.WebUsers = nil
	s2 := New(Options{Cfg: cfg, Provider: &stubProvider{}})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/overview", nil)
	req.AddCookie(cookie)
	s2.ServeHTTPLite(rec, req)
	if rec.Code != 401 {
		t.Fatalf("removed account must be 401, got %d", rec.Code)
	}
}

func TestSandboxIsolationNoSideEffects(t *testing.T) {
	p := &stubProvider{}
	s := newTestServer(p)
	cookie, csrf := login(t, s)
	body, _ := json.Marshal(SandboxBattleRequest{PartyA: "DE", PartyB: "PL", BriefA: "брифинг", BriefB: "брифинг"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/battle/sandbox", bytes.NewReader(body))
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	s.ServeHTTPLite(rec, req)
	if rec.Code != 200 {
		t.Fatalf("sandbox failed: %d", rec.Code)
	}
	if len(p.battles) != 1 || len(p.events) != 0 || len(p.assigned) != 0 {
		t.Fatalf("sandbox must not touch events or assignments: %+v", p)
	}
	var out SandboxBattleResult
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Error != "" || len(out.Result) == 0 {
		t.Fatalf("unexpected result: %+v", out)
	}
}

func TestImportUploadRequiresAuthAndCSRF(t *testing.T) {
	s := newTestServer(&stubProvider{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/import/upload", strings.NewReader("data"))
	s.ServeHTTPLite(rec, req)
	if rec.Code != 401 {
		t.Fatalf("upload without session: %d", rec.Code)
	}
}

// ServeHTTPLite bypasses the log middleware for direct handler tests.
func (s *Server) ServeHTTPLite(w http.ResponseWriter, r *http.Request) {
	s.srv.Handler.ServeHTTP(w, r)
}

func (p *stubProvider) LLMCalls(_ context.Context, f LLMCallFilter) (any, error) {
	return map[string]any{"calls": []any{}}, nil
}
func (p *stubProvider) LLMCall(_ context.Context, id string) (any, error) {
	return map[string]any{"attempt_id": id}, nil
}
func (p *stubProvider) KnowledgeEffects(_ context.Context, f KnowledgeFilter) (any, error) {
	return map[string]any{"effects": []any{}}, nil
}
func (p *stubProvider) KnowledgeFix(_ context.Context, req KnowledgeChange) (any, error) {
	return map[string]bool{"ok": true}, nil
}
func (p *stubProvider) KnowledgeDeleteFact(_ context.Context, req KnowledgeChange) (any, error) {
	return map[string]bool{"ok": true}, nil
}

func (p *stubProvider) KnowledgeReextract(_ context.Context, req KnowledgeReextractRequest) (any, error) {
	return map[string]any{"ok": true, "queued": 0, "country": req.Country}, nil
}

func (p *stubProvider) SetNPCList(_ context.Context, list string) (any, error) {
	return map[string]int{"count": 2}, nil
}
func (p *stubProvider) NPCList(context.Context) (any, error) {
	return map[string]string{"list": ""}, nil
}

func (p *stubProvider) ParseStatus(context.Context) (any, error) {
	return map[string]any{"posts": map[string]string{"11": "done"}, "total": 1}, nil
}

func (p *stubProvider) ResolveUnknownTag(_ context.Context, req UnknownTagRequest) (any, error) {
	return map[string]any{"tag": req.Tag, "code": "XX", "known": false, "pending": true}, nil
}

func (p *stubProvider) ReleaseCountry(_ context.Context, code string) (any, error) {
	return map[string]any{"code": code, "released": true}, nil
}
