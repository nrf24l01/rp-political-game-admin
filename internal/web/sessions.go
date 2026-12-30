// Package web is the admin panel for the game host: a small HTTP server with
// stateless JWT cookie sessions, CSRF protection and a REST+SSE API over the
// game modules. It binds only to the configured loopback address and serves
// the embedded Vue build. The package owns no game rules.
package web

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"sync"
	"time"
)

const sessionCookie = "web_session"

// session is the account view the handlers see, rebuilt from the cookie
// token on every request. Nothing here is stored server-side.
type session struct {
	Login string
	CSRF  string
	// TelegramID links the account to a trusted Telegram host for audit.
	// It is resolved from the configured account list, never from the token.
	TelegramID int64
	// JTI and Expires serve the logout denylist: the id is dropped until the
	// token's own lifetime ends.
	JTI     string
	Expires time.Time
}

// denylist is the in-memory logout list: token ids dropped until their own
// expiry. A restart forgets it; the browser cookie is already cleared, so a
// remembered token alone is not enough to come back.
type denylist struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func newDenylist() *denylist { return &denylist{m: map[string]time.Time{}} }

// add drops one token id until its expiry.
func (d *denylist) add(jti string, exp time.Time) {
	d.mu.Lock()
	d.m[jti] = exp
	d.mu.Unlock()
}

// has reports whether the id is logged out and sweeps expired entries.
func (d *denylist) has(jti string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for id, exp := range d.m {
		if now.After(exp) {
			delete(d.m, id)
		}
	}
	_, ok := d.m[jti]
	return ok
}

// randomID returns a url-safe 32-byte id.
func randomID() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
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
func setSessionCookie(w http.ResponseWriter, token string, ttl time.Duration, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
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
