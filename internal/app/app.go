// Package app contains only lifecycle and transport code shared by the two processes.
package app

import (
	"context"
	"fmt"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// Version is set at build time with -ldflags -X.
var Version = "dev"

func Env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
func Run(role, logLevel string, start func(context.Context, *bus.Bus, func(func(context.Context) bool)) error) {
	var level slog.Level
	if logLevel == "" || level.UnmarshalText([]byte(logLevel)) != nil {
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level})).With("role", role, "version", Version))
	metrics.BuildInfo.Reset()
	metrics.BuildInfo.WithLabelValues(role, Version).Set(1)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	if err := serve(ctx, role, start); err != nil && ctx.Err() == nil {
		metrics.Error(role, "internal")
		slog.Error("service_failed", "type", fmt.Sprintf("%T", err))
		os.Exit(1)
	}
}
func serve(ctx context.Context, role string, start func(context.Context, *bus.Bus, func(func(context.Context) bool)) error) error {
	prefix := "NATS_" + strings.ToUpper(role) + "_"
	boot, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	b, err := bus.Connect(boot, role, os.Getenv("NATS_URL"), os.Getenv(prefix+"USER"), os.Getenv(prefix+"PASSWORD"))
	if err != nil {
		return err
	}
	defer b.NC.Close()
	l, err := net.Listen("tcp", "127.0.0.1:8000")
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	s := &http.Server{ReadHeaderTimeout: 2 * time.Second}
	defer func() { _ = s.Close() }()
	return start(ctx, b, func(check func(context.Context) bool) {
		s.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/metrics" {
				metrics.Handler().ServeHTTP(w, r)
				return
			}
			c, done := context.WithTimeout(r.Context(), 2*time.Second)
			defer done()
			if r.URL.Path != "/ping" || !b.NC.IsConnected() || !check(c) {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(200)
		})
		go func() {
			if err := s.Serve(l); err != nil && err != http.ErrServerClosed {
				metrics.Error(role, "internal")
				slog.Error("probe_failed")
			}
		}()
	})
}
