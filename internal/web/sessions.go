// Package web is the admin panel for the game host: a small HTTP server with
// cookie sessions, CSRF protection and a REST+SSE API over the game modules.
// It binds only to the configured loopback address and serves the embedded
// Vue build. The package owns no game rules.
package web

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"sync"
	"time"
)

const sessionCookie = "web_session"

// session is a server-side session. Only the random ID travels in a cookie;
// the store keeps the CSRF secret and the owner.
type session struct {
	Login    string
	CSRF     string
	Created  time.Time
	LastSeen time.Time
	// TelegramID links the account to a trusted Telegram host for audit.
	// It is resolved at login from the configured account list.
	TelegramID int64
}

// sessions is an in-memory store with TTL sweeping. Sessions do not survive a
// restart, which is acceptable for a single-host admin panel.
type sessions struct {
	mu  sync.Mutex
	m   map[string]*session
	ttl time.Duration
}

func newSessions(ttl time.Duration) *sessions {
	return &sessions{m: map[string]*session{}, ttl: ttl}
}

func (s *sessions) new(login string, telegramID int64) (id string, sess *session, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	id = base64.RawURLEncoding.EncodeToString(raw)
	csrf := make([]byte, 32)
	if _, err := rand.Read(csrf); err != nil {
		return "", nil, err
	}
	// Separate sessions per account: each login gets its own session and its
	// own CSRF secret.
	sess = &session{Login: login, TelegramID: telegramID, CSRF: base64.RawURLEncoding.EncodeToString(csrf), Created: time.Now(), LastSeen: time.Now()}
	s.mu.Lock()
	s.m[id] = sess
	s.mu.Unlock()
	return id, sess, nil
}

func (s *sessions) get(id string) (*session, bool) {
	if id == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[id]
	if !ok {
		return nil, false
	}
	if time.Since(sess.LastSeen) > s.ttl {
		delete(s.m, id)
		return nil, false
	}
	sess.LastSeen = time.Now()
	return sess, true
}

func (s *sessions) drop(id string) {
	s.mu.Lock()
	delete(s.m, id)
	s.mu.Unlock()
}

// sweep drops expired sessions; the server calls it from a ticker.
func (s *sessions) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range s.m {
		if time.Since(sess.LastSeen) > s.ttl {
			delete(s.m, id)
		}
	}
}

func (s *sessions) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// limiter bounds failed logins per remote address. Successful login resets the
// counter; a locked address gets a plain "too many attempts" without timing
// hints.
type limiter struct {
	mu     sync.Mutex
	fails  map[string]*failures
	limit  int
	window time.Duration
}

type failures struct {
	count    int
	windowAt time.Time
	lockedAt time.Time
}

func newLimiter(limit int, window time.Duration) *limiter {
	return &limiter{fails: map[string]*failures{}, limit: limit, window: window}
}

func (l *limiter) locked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, ok := l.fails[key]
	if !ok {
		return false
	}
	return time.Since(f.lockedAt) < l.window && f.count >= l.limit
}

func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	f, ok := l.fails[key]
	if !ok || now.Sub(f.windowAt) > l.window {
		f = &failures{windowAt: now}
		l.fails[key] = f
	}
	f.count++
	if f.count >= l.limit {
		f.lockedAt = now
	}
}

func (l *limiter) reset(key string) {
	l.mu.Lock()
	delete(l.fails, key)
	l.mu.Unlock()
}

// setSessionCookie writes the session cookie with HttpOnly and SameSite=Lax.
// The panel is loopback-only, so Secure stays off unless the request is TLS.
func setSessionCookie(w http.ResponseWriter, id string, ttl time.Duration, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: id, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: secure,
		MaxAge: int(ttl / time.Second),
	})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}
