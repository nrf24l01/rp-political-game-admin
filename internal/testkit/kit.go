//go:build integration || e2e || live || upgrade

// Package testkit creates fresh PostgreSQL schemas and real file-backed JetStream servers.
package testkit

import (
	"context"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"os"
	"testing"
	"time"
)

func Database(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("use make integration or make e2e")
	}
	ctx := t.Context()
	p, err := pgxpool.New(ctx, base)
	Must(t, err)
	schema := "test_" + uuid.NewString()[:8]
	_, err = p.Exec(ctx, "create schema "+schema)
	Must(t, err)
	t.Cleanup(func() {
		defer p.Close()
		_, err := p.Exec(context.Background(), "drop schema "+schema+" cascade")
		if err != nil {
			t.Error(err)
		}
	})
	dsn := base + "&search_path=" + schema
	db, err := postgres.Open(ctx, dsn)
	Must(t, err)
	t.Cleanup(db.Close)
	return db, dsn
}

func Must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func Server(t *testing.T) *server.Server {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	Must(t, err)
	srv.Start()
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("broker not ready")
	}
	return srv
}
func Connect(t *testing.T, url, role string) *bus.Bus {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	b, err := bus.Connect(ctx, role, url, "", "")
	Must(t, err)
	t.Cleanup(b.NC.Close)
	return b
}
