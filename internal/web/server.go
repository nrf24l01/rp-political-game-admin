package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/config"
)

//go:embed all:static/dist
var dist embed.FS

// Provider is the game-side surface the panel needs. The composition root in
// internal/game implements it; tests stub it.
type Provider interface {
	Overview(ctx context.Context) (any, error)
	Events(ctx context.Context, f EventFilter) (any, error)
	AddEvent(ctx context.Context, req AddEventRequest) (any, error)
	RetryExtract(ctx context.Context, req RetryExtractRequest) (any, error)
	EventAction(ctx context.Context, req EventActionRequest) (any, error)
	Countries(ctx context.Context) (any, error)
	AssignCountry(ctx context.Context, code string, playerID int64) error
	SetCountryActive(ctx context.Context, code string, active bool) error
	SetNPC(ctx context.Context, code string, enabled bool) error
	Players(ctx context.Context) (any, error)
	SetTag(ctx context.Context, tag, country string, playerID int64, source string) error
	SuggestTags(ctx context.Context) (any, error)
	ResolveUnknownTag(ctx context.Context, req UnknownTagRequest) (any, error)
	FetchTagHints(ctx context.Context, authors []int64) (any, error)
	Knowledge(ctx context.Context, country, query, day string) (any, error)
	CountryTitles(ctx context.Context) (any, error)
	AddCountryTitle(ctx context.Context, title string) (any, error)
	RenameCountryTitle(ctx context.Context, code, title string) error
	DeleteCountryTitle(ctx context.Context, code string) error
	ReleaseCountry(ctx context.Context, code string) (any, error)
	SetNPCList(ctx context.Context, list string) (any, error)
	NPCList(ctx context.Context) (any, error)
	SandboxBattle(ctx context.Context, req SandboxBattleRequest) (*SandboxBattleResult, error)
	ImportPreview(ctx context.Context, name string, data []byte) (any, error)
	ImportPreviewOptions(ctx context.Context, up ImportUpload) (any, error)
	ImportState(ctx context.Context) (any, error)
	ImportStart(ctx context.Context) error
	ImportPause(ctx context.Context) error
	ImportResume(ctx context.Context) error
	Stats(ctx context.Context) (any, error)
	Journal(ctx context.Context) (any, error)
	ParseStatus(ctx context.Context) (any, error)
	LLMCalls(ctx context.Context, f LLMCallFilter) (any, error)
	LLMCall(ctx context.Context, id string) (any, error)
	KnowledgeEffects(ctx context.Context, f KnowledgeFilter) (any, error)
	KnowledgeFix(ctx context.Context, req KnowledgeChange) (any, error)
	KnowledgeDeleteFact(ctx context.Context, req KnowledgeChange) (any, error)
	KnowledgeReextract(ctx context.Context, req KnowledgeReextractRequest) (any, error)
}

// Hosted is the audit attribution: every mutating provider call carries the
// acting panel account's linked Telegram host id.
type Hosted interface {
	WithHost(ctx context.Context, telegramID int64) context.Context
}

// Options configures the panel server.
type Options struct {
	Cfg      config.Game
	Provider Provider
	Now      func() time.Time
}

// Server owns the loopback HTTP listener of the admin panel.
type Server struct {
	opt  Options
	sess *sessions
	lim  *limiter
	Hub  *Hub
	srv  *http.Server
}

// New wires handlers and the embedded frontend.
func New(opt Options) *Server {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	s := &Server{opt: opt, sess: newSessions(opt.Cfg.WebSessionTTL), lim: newLimiter(5, 5*time.Minute), Hub: newHub()}
	mux := http.NewServeMux()

	// Static frontend: the built Vue app; / serves index.html, assets by
	// name. The catch-all is registered last; exact routes above win.
	// Unknown API paths stay 404.
	sub, _ := fs.Sub(dist, "static/dist")
	files := http.FileServerFS(sub)
	mux.HandleFunc("GET /api/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /{$}", s.index(files))
	mux.Handle("GET /{path...}", s.index(files))

	// Public API.
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /api/me", s.me)

	// Protected API: session + CSRF on every mutating call.
	auth := s.requireAuth
	mux.HandleFunc("GET /api/overview", auth(s.data(s.opt.Provider.Overview)))
	mux.HandleFunc("GET /api/parse-status", auth(s.parseStatus))
	mux.HandleFunc("GET /api/events", auth(s.events))
	mux.HandleFunc("POST /api/events", auth(s.mutate(s.opt.Provider.AddEvent)))
	mux.HandleFunc("POST /api/events/retry-extract", auth(s.mutate(s.opt.Provider.RetryExtract)))
	mux.HandleFunc("POST /api/events/action", auth(s.mutate(s.opt.Provider.EventAction)))
	mux.HandleFunc("GET /api/countries", auth(s.data(s.opt.Provider.Countries)))
	mux.HandleFunc("POST /api/countries/{code}/assign", auth(s.country(s.assignCountry)))
	mux.HandleFunc("POST /api/countries/{code}/active", auth(s.country(s.countryActive)))
	mux.HandleFunc("POST /api/countries/{code}/npc", auth(s.country(s.npcEnabled)))
	mux.HandleFunc("GET /api/players", auth(s.data(s.opt.Provider.Players)))
	mux.HandleFunc("POST /api/players/tag", auth(s.mutate(s.setTag)))
	mux.HandleFunc("POST /api/players/fetch-tags", auth(s.fetchTagHints))
	mux.HandleFunc("POST /api/players/suggest", auth(s.data(s.opt.Provider.SuggestTags)))
	mux.HandleFunc("POST /api/players/resolve-tag", auth(s.mutate(s.resolveUnknownTag)))
	mux.HandleFunc("GET /api/knowledge", auth(s.knowledge))
	mux.HandleFunc("GET /api/countries/titles", auth(s.data(s.opt.Provider.CountryTitles)))
	mux.HandleFunc("POST /api/countries/titles", auth(s.mutate(s.addCountryTitle)))
	mux.HandleFunc("GET /api/countries/npc-list", auth(s.data(s.opt.Provider.NPCList)))
	mux.HandleFunc("POST /api/countries/npc-list", auth(s.mutate(s.setNPCList)))
	mux.HandleFunc("POST /api/country-titles/{code}", auth(s.country(s.renameCountryTitle)))
	mux.HandleFunc("DELETE /api/country-titles/{code}", auth(s.country(s.deleteCountryTitle)))
	mux.HandleFunc("POST /api/countries/{code}/release", auth(s.country(s.releaseCountry)))
	mux.HandleFunc("POST /api/battle/sandbox", auth(s.sandbox))
	mux.HandleFunc("POST /api/import/upload", auth(s.importUpload))
	mux.HandleFunc("GET /api/import", auth(s.data(s.opt.Provider.ImportState)))
	mux.HandleFunc("POST /api/import/start", auth(s.importStart))
	mux.HandleFunc("POST /api/import/pause", auth(s.importPause))
	mux.HandleFunc("POST /api/import/resume", auth(s.importResume))
	mux.HandleFunc("GET /api/stats", auth(s.data(s.opt.Provider.Stats)))
	mux.HandleFunc("GET /api/journal", auth(s.data(s.opt.Provider.Journal)))
	mux.HandleFunc("GET /api/knowledge-effects", auth(s.knowledgeEffects))
	mux.HandleFunc("POST /api/knowledge-effects/fix", auth(s.knowledgeChange("fix")))
	mux.HandleFunc("POST /api/knowledge-effects/delete", auth(s.knowledgeChange("delete")))
	mux.HandleFunc("POST /api/knowledge-effects/reextract", auth(s.knowledgeReextract))
	mux.HandleFunc("GET /api/llmcalls", auth(s.llmCalls))
	mux.HandleFunc("GET /api/llmcalls/{id}", auth(s.llmCall))
	mux.HandleFunc("GET /api/stream", auth(s.stream))
	s.srv = &http.Server{Handler: s.log(mux), ReadHeaderTimeout: 5 * time.Second}
	return s
}

// ListenAndServe binds the configured loopback address and serves until ctx is
// cancelled, then drains connections within the grace period.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.Serve(ln) }()
	<-ctx.Done()
	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.srv.Shutdown(shCtx)
	return nil
}

func (s *Server) log(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never log query strings: they can carry search text and message IDs.
		start := time.Now()
		next.ServeHTTP(w, r)
		slog.Debug("web_request", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start).String())
	})
}

// index serves the SPA shell for every frontend route and any asset file
// that exists under the embedded dist.
func (s *Server) index(files http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Sessions are not required to serve the shell; the app itself
		// redirects to /login when /api/me reports a guest.
		if _, err := fs.Stat(sub2, "index.html"); err != nil {
			http.Error(w, "frontend not built", http.StatusServiceUnavailable)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/") || strings.Contains(r.URL.Path, "..") {
			http.NotFound(w, r)
			return
		}
		if f, err := sub2.Open(strings.TrimPrefix(r.URL.Path, "/")); err == nil {
			st, statErr := f.Stat()
			_ = f.Close()
			// Serve real files (chunks, css); everything else gets the shell.
			if statErr == nil && !st.IsDir() {
				files.ServeHTTP(w, r)
				return
			}
		}
		index, err := fs.ReadFile(sub2, "index.html")
		if err != nil {
			http.Error(w, "frontend not built", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(index)
	}
}

var sub2, _ = fs.Sub(dist, "static/dist")

// current returns the live session for the request cookie.
func (s *Server) current(w http.ResponseWriter, r *http.Request) (*session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, false
	}
	sess, ok := s.sess.get(c.Value)
	if !ok {
		clearSessionCookie(w)
		return nil, false
	}
	return sess, true
}

// hostKey carries the acting web account's Telegram id through the context
// so game operations audit the real initiator.
type hostKey struct{}

func withHostCtx(ctx context.Context, telegramID int64) context.Context {
	return context.WithValue(ctx, hostKey{}, telegramID)
}

// withHostReq returns the request with the acting host in its context.
func withHostReq(r *http.Request, sess *session) *http.Request {
	return r.WithContext(withHostCtx(r.Context(), sess.TelegramID))
}

// HostFrom returns the acting Telegram host stored by the web layer, 0 when
// absent (tests, direct calls).
func HostFrom(ctx context.Context) int64 {
	id, _ := ctx.Value(hostKey{}).(int64)
	return id
}

func (s *Server) writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type apiError struct {
	Error string `json:"error"`
}

func (s *Server) fail(w http.ResponseWriter, code int, msg string) {
	s.writeJSON(w, code, apiError{Error: msg})
}

// requireAuth guards handlers; it answers 401 without leaking whether a
// session existed. CSRF is checked for mutating methods inside mutate() and
// every other POST.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.current(w, r); !ok {
			s.fail(w, http.StatusUnauthorized, "требуется вход")
			return
		}
		next(w, r)
	}
}

// csrfOK verifies the session-bound token on mutating requests and that the
// Origin, when present, matches the Host.
func csrfOK(r *http.Request, sess *session) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u := r.Host
		if !strings.Contains(origin, "//"+u) && !strings.Contains(origin, "//"+u+":") {
			return false
		}
	}
	token := r.Header.Get("X-CSRF-Token")
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRF)) == 1
}

// mutate wraps a JSON-mutating handler: session, CSRF, JSON body.
func (s *Server) mutate[T any](fn func(ctx context.Context, req T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.current(w, r)
		if !ok {
			s.fail(w, http.StatusUnauthorized, "требуется вход")
			return
		}
		if !csrfOK(r, sess) {
			s.fail(w, http.StatusForbidden, "csrf")
			return
		}
		var req T
		if r.Body != nil && r.ContentLength != 0 {
			lim := &ioLimited{r: r, left: 1 << 20}
			dec := json.NewDecoder(lim)
			if err := dec.Decode(&req); err != nil {
				s.fail(w, http.StatusBadRequest, "неверный JSON")
				return
			}
		}
		out, err := fn(withHostCtx(r.Context(), sess.TelegramID), req)
		if err != nil {
			s.fail(w, http.StatusBadRequest, safeMessage(err))
			return
		}
		s.writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) data(fn func(ctx context.Context) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := fn(r.Context())
		if err != nil {
			s.fail(w, http.StatusBadRequest, safeMessage(err))
			return
		}
		s.writeJSON(w, http.StatusOK, out)
	}
}

// safeMessage turns provider errors into short user-facing Russian text
// without internal details.
func safeMessage(err error) string {
	if err == nil {
		return "внутренняя ошибка"
	}
	msg := err.Error()
	for _, frag := range []string{"password", "token", "api_key", "secret"} {
		if strings.Contains(strings.ToLower(msg), frag) {
			return "внутренняя ошибка"
		}
	}
	return msg
}

type ioLimited struct {
	r    *http.Request
	left int64
}

func (l *ioLimited) Read(p []byte) (int, error) {
	if l.left <= 0 {
		return 0, errors.New("request_too_large")
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Body.Read(p)
	l.left -= int64(n)
	return n, err
}
