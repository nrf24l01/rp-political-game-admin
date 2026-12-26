package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/game"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/telegram"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/store"
)

func main() {
	cfg, err := game.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		os.Exit(1)
	}
	app.Run("game", cfg.LogLevel, func(ctx context.Context, b *bus.Bus, ready func(func(context.Context) bool)) error {
		return run(ctx, b, ready, cfg)
	})
}

func run(ctx context.Context, b *bus.Bus, ready func(func(context.Context) bool), cfg game.Config) error {
	p, err := store.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer p.Close()
	g := game.New(p, b, cfg)
	if err := g.Init(ctx); err != nil {
		return err
	}
	metrics.RegisterProjectStats(g.ProjectStats)
	client := telegram.New(cfg.BaseURL, os.Getenv("TELEGRAM_BOT_TOKEN"))
	g.Messenger = client
	ready(func(c context.Context) bool {
		if p.Ping(c) != nil {
			return false
		}
		var one int
		return p.QueryRow(c, `select 1 from game where id=1`).Scan(&one) == nil
	})

	errs := make(chan error, 2)
	go func() { errs <- g.Serve(ctx) }()
	go func() {
		errs <- client.Poll(ctx, func(c context.Context, u telegram.Update) error {
			if err := g.Handle(c, u); err != nil {
				metrics.Error("game", "internal")
				slog.Warn("update_deferred", "update", u.ID)
				return err
			}
			return nil
		})
	}()
	go background(ctx, g)
	select {
	case <-ctx.Done():
		return nil
	case err := <-errs:
		if err == nil || errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
}

func background(ctx context.Context, g *game.Game) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	npc := time.NewTicker(5 * time.Second)
	defer npc.Stop()
	clean := time.NewTicker(time.Minute)
	defer clean.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = g.PublishOutbox(ctx)
		case <-npc.C:
			g.TickNPC(ctx)
		case <-clean.C:
			g.Cleanup(ctx)
		}
	}
}
