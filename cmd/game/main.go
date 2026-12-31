package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
	"github.com/nrf24l01/rp-political-game-admin/internal/game"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "check-config" {
		os.Exit(checkConfig())
	}
	f, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		os.Exit(config.ExitCode(err))
	}
	cfg, err := config.ForGame(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		os.Exit(config.ExitCode(err))
	}
	if len(os.Args) > 1 && os.Args[1] == "restore-war-event" {
		if err := restoreWarEvent(cfg, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	app.Run("game", cfg.LogLevel, func(ctx context.Context, l *app.Lifecycle) error {
		return run(ctx, l, cfg)
	})
}

func restoreWarEvent(cfg config.Game, args []string) error {
	if len(args) != 2 {
		return errors.New("restore-war-event THREAD_ID MESSAGE_ID")
	}
	thread, e1 := strconv.ParseInt(args[0], 10, 64)
	msg, e2 := strconv.ParseInt(args[1], 10, 64)
	if e1 != nil || e2 != nil || thread <= 0 || msg <= 0 {
		return errors.New("нужны положительные номера темы и сообщения")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dsn, err := config.DatabaseURL()
	if err != nil {
		return err
	}
	pool, err := postgres.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	g, err := game.New(pool, nil, cfg)
	if err != nil {
		return err
	}
	if err := g.Init(ctx); err != nil {
		return err
	}
	return g.RestoreWarEvent(ctx, thread, msg)
}

// checkConfig validates only Game's slice of config.yml. It never starts
// polling, migrations, registration or prints secret values.
func checkConfig() int {
	f, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		return config.ExitCode(err)
	}
	cfg, err := config.ForGame(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		return config.ExitCode(err)
	}
	if err := config.ValidateScenario(cfg.Scenario); err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		return config.ExitCode(err)
	}
	fmt.Println("config_ok role=game", config.Describe(f))
	return 0
}

func run(ctx context.Context, l *app.Lifecycle, cfg config.Game) error {
	dsn, err := config.DatabaseURL()
	if err != nil {
		return app.Fail("config.required", false, err)
	}
	if err := config.ValidateScenario(cfg.Scenario); err != nil {
		return app.Fail(config.CodeOf(err), false, err)
	}
	pool, err := postgres.Open(ctx, dsn)
	if err != nil {
		return app.Fail("database.unavailable", true, err)
	}
	l.OnShutdown(func(context.Context) error { pool.Close(); return nil })

	g, err := game.New(pool, l.Bus, cfg)
	if err != nil {
		return app.Fail("game.init_failed", false, err)
	}
	if err := g.Init(ctx); err != nil {
		return app.Fail("database.init_failed", false, err)
	}
	metrics.RegisterProjectStats(g.ProjectStats)

	tg := client.New(cfg.BaseURL, cfg.Token.Reveal())
	g.SetMessenger(tg)

	// One startup identity check. A transport failure is recoverable: polling
	// retries and readiness reports the dependency as degraded. A rejection is a
	// configuration error and stops the process.
	var botOK atomic.Bool
	checkIdentity := func(c context.Context) error {
		me, err := tg.GetMe(c)
		if err != nil {
			botOK.Store(false)
			return err
		}
		if me.ID != cfg.BotID {
			botOK.Store(false)
			return errors.New("bot identity does not match token")
		}
		botOK.Store(true)
		return nil
	}
	startup, cancelStartup := context.WithTimeout(ctx, 10*time.Second)
	err = checkIdentity(startup)
	cancelStartup()
	if errors.Is(err, client.ErrRejected) {
		return app.Fail("telegram.unauthorized", false, err)
	}
	if err != nil {
		slog.Warn("telegram_degraded", "code", "telegram.unavailable")
	}

	var initialized atomic.Bool
	l.Register("init", func(context.Context) error {
		if !initialized.Load() {
			return errors.New("starting")
		}
		return nil
	})
	l.Register("database", func(c context.Context) error {
		if err := pool.Ping(c); err != nil {
			return errors.New("unavailable")
		}
		if err := g.Ready(c); err != nil {
			return errors.New("game_row_unavailable")
		}
		return nil
	})
	l.Register("telegram", func(context.Context) error {
		if !botOK.Load() {
			return errors.New("unavailable")
		}
		return nil
	})
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				c, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := checkIdentity(c); err != nil {
					slog.Warn("telegram_degraded", "code", "telegram.unavailable")
				}
				cancel()
			}
		}
	}()

	initialized.Store(true)
	// Migrate the admin DM only through an authenticated private update. Readiness
	// does not depend on message frequency.
	errs := make(chan error, 3)
	go func() { errs <- g.Serve(ctx) }()
	go func() {
		errs <- tg.Poll(ctx, func(c context.Context, u client.Update) error {
			if err := g.Handle(c, u); err != nil {
				metrics.Error("game", "internal")
				slog.Warn("update_deferred", "update", u.ID)
				l.Degrade("telegram", "update_failed")
				return err
			}
			l.Recover("telegram")
			return nil
		})
	}()
	go background(ctx, g)

	// The admin web panel: optional, loopback-only, session-authenticated.
	// Without credentials in config.yml the panel stays off entirely.
	// The provider HTTP journal consumer runs regardless of the panel: the
	// journal is an operational record, not a web feature. Closed subject,
	// game role only.
	go g.ServeLLMLog(ctx)
	if cfg.WebEnabled {
		g.WebHub = web.NewHub()
		srv := web.New(web.Options{Cfg: cfg, Provider: g})
		go func() { errs <- srv.ListenAndServe(ctx, cfg.WebAddr) }()
		go g.RunWebImportLoop(ctx)
		slog.Info("web_started", "addr", cfg.WebAddr)
	} else {
		slog.Info("web_disabled", "reason", "web.login or web.password missing in config.yml")
	}

	select {
	case <-ctx.Done():
		return nil
	case err := <-errs:
		if err == nil || errors.Is(err, context.Canceled) {
			return nil
		}
		if errors.Is(err, client.ErrRejected) {
			return app.Fail("telegram.unauthorized", false, err)
		}
		return app.Fail("game.failed", true, err)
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
			if err := g.PublishOutbox(ctx); err != nil {
				metrics.Error("nats", "publish")
			}
			if err := g.DeliverPending(ctx); err != nil {
				metrics.Error("db", "internal")
			}
		case <-npc.C:
			g.TickNPC(ctx)
		case <-clean.C:
			g.Cleanup(ctx)
		}
	}
}
