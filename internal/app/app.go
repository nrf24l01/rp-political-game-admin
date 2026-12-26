// Package app contains process lifecycle, health probes and graceful shutdown
// shared by the two binaries. It owns no game rules.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Version is the source commit of the published image, injected with -ldflags.
var Version = "dev"

// Error is a safe startup failure with a stable code.
type Error struct {
	Code      string
	Retryable bool
	Err       error
}

func (e *Error) Error() string { return e.Code }
func (e *Error) Unwrap() error { return e.Err }

// Fail wraps err with a stable, non-secret code.
func Fail(code string, retryable bool, err error) error {
	return &Error{Code: code, Retryable: retryable, Err: err}
}

// Classify extracts a stable code from an error.
func Classify(err error) (string, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Code, e.Retryable
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "lifecycle.canceled", false
	}
	return "internal", false
}

// Probe is a named readiness dependency.
type Probe func(context.Context) error

// Lifecycle is the process-wide readiness registry. Every check has a bounded
// timeout so a hung dependency cannot block the probe endpoint.
type Lifecycle struct {
	Role string
	Bus  *bus.Bus

	mu       sync.Mutex
	probes   map[string]Probe
	order    []string
	degraded map[string]string
	stopping bool
	cleanups []func(context.Context) error
}

func newLifecycle(role string, b *bus.Bus) *Lifecycle {
	return &Lifecycle{Role: role, Bus: b, probes: map[string]Probe{}, degraded: map[string]string{}}
}

// Register adds a readiness dependency. Checks run under a two-second budget.
func (l *Lifecycle) Register(name string, check Probe) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.probes[name]; !ok {
		l.order = append(l.order, name)
	}
	l.probes[name] = check
}

// Degrade marks a dependency unhealthy without stopping recoverable work.
func (l *Lifecycle) Degrade(name, code string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.degraded[name] = code
}

// Recover clears a degraded marker after a successful retry.
func (l *Lifecycle) Recover(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.degraded, name)
}

// OnShutdown registers cleanup that runs after new work stops, within the
// bounded grace period.
func (l *Lifecycle) OnShutdown(fn func(context.Context) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cleanups = append(l.cleanups, fn)
}

func (l *Lifecycle) beginStop() {
	l.mu.Lock()
	l.stopping = true
	l.mu.Unlock()
}

// Ready returns nil only when every dependency passes.
func (l *Lifecycle) Ready(ctx context.Context) error {
	l.mu.Lock()
	if l.stopping {
		l.mu.Unlock()
		return errors.New("lifecycle.stopping")
	}
	order := append([]string{}, l.order...)
	probes := make(map[string]Probe, len(l.probes))
	for k, v := range l.probes {
		probes[k] = v
	}
	degraded := make(map[string]string, len(l.degraded))
	for k, v := range l.degraded {
		degraded[k] = v
	}
	l.mu.Unlock()

	for name, code := range degraded {
		if code != "" {
			return fmt.Errorf("%s:%s", name, code)
		}
	}
	for _, name := range order {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := probes[name](c)
		cancel()
		if err != nil {
			return fmt.Errorf("%s:%w", name, err)
		}
	}
	return nil
}

// Run starts the process, serves probes from the first moment and stops in a
// fixed order: readiness off, bounded drain, cleanup, broker close, HTTP close.
func Run(role, logLevel string, start func(context.Context, *Lifecycle) error) {
	var level slog.Level
	if logLevel == "" || level.UnmarshalText([]byte(logLevel)) != nil {
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})).With("role", role, "version", Version))
	metrics.BuildInfo.Reset()
	metrics.BuildInfo.WithLabelValues(role, Version).Set(1)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()

	err := serve(ctx, role, start)
	if err != nil && ctx.Err() == nil {
		code, retryable := Classify(err)
		metrics.Error(role, code)
		slog.Error("service_failed", "code", code, "retryable", retryable)
		os.Exit(1)
	}
	slog.Info("service_stopped")
}

func serve(ctx context.Context, role string, start func(context.Context, *Lifecycle) error) error {
	boot, cancelBoot := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelBoot()

	url, user, password := config.NATSCredentials(role)
	b, err := bus.Connect(boot, role, url, user, password)
	if err != nil {
		return Fail("nats.unavailable", true, err)
	}
	defer b.NC.Close()

	l := newLifecycle(role, b)
	l.Register("nats", func(context.Context) error {
		if !b.NC.IsConnected() {
			return errors.New("not connected")
		}
		return nil
	})

	addr := envOr("PROBE_ADDR", "127.0.0.1:8000")
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return Fail("probe.bind_failed", false, err)
	}
	defer func() { _ = listener.Close() }()
	srv := &http.Server{
		ReadHeaderTimeout: 2 * time.Second,
		Handler:           probeHandler(l),
	}
	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	done := make(chan error, 1)
	go func() { done <- start(ctx, l) }()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-done:
		runErr = err
		done = nil
	case err := <-serveErr:
		runErr = Fail("probe.failed", false, err)
	}

	// Stop accepting new work and report not-ready before draining.
	l.beginStop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if done != nil {
		select {
		case err := <-done:
			if runErr == nil {
				runErr = err
			}
		case <-shutdownCtx.Done():
			runErr = Fail("lifecycle.shutdown_timeout", false, shutdownCtx.Err())
		}
	}
	l.mu.Lock()
	cleanups := append([]func(context.Context) error{}, l.cleanups...)
	l.mu.Unlock()
	for _, fn := range cleanups {
		if err := fn(shutdownCtx); err != nil {
			slog.Warn("cleanup_failed", "code", "lifecycle.cleanup")
		}
	}
	_ = b.NC.Drain()
	_ = srv.Shutdown(shutdownCtx)
	if runErr != nil && ctx.Err() != nil && errors.Is(runErr, context.Canceled) {
		return nil
	}
	return runErr
}

func probeHandler(l *Lifecycle) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			metrics.Handler().ServeHTTP(w, r)
		case "/live":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("alive\n"))
		case "/ready", "/ping":
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := l.Ready(ctx); err != nil {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprintf(w, "not ready: %s\n", safeReason(err))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ready\n"))
		default:
			http.NotFound(w, r)
		}
	})
}

// safeReason keeps probe output to known codes without leaking DSNs or tokens.
func safeReason(err error) string {
	msg := err.Error()
	if len(msg) > 120 {
		msg = msg[:120]
	}
	if strings.Contains(msg, "://") || strings.Contains(msg, "@") {
		return "dependency_unavailable"
	}
	return msg
}

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}
