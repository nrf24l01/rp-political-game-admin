package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/provider"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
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
	cfg, err := config.ForEngine(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		os.Exit(config.ExitCode(err))
	}
	app.Run("engine", cfg.LogLevel, func(ctx context.Context, l *app.Lifecycle) error {
		return run(ctx, l, cfg)
	})
}

// checkConfig validates only Engine's slice. It does not call the provider and
// does not print the key.
func checkConfig() int {
	f, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		return config.ExitCode(err)
	}
	if _, err := config.ForEngine(f); err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		return config.ExitCode(err)
	}
	fmt.Println("config_ok role=engine", config.Describe(f))
	return 0
}

func run(ctx context.Context, l *app.Lifecycle, cfg config.Engine) error {
	limits, err := runtime.DefaultConfig().WithDeadlines(cfg.LLM.StageDeadlines)
	if err != nil {
		return app.Fail("runtime.invalid_config", false, err)
	}

	model, err := provider.NewConfigured(cfg.LLM.BaseURL, cfg.LLM.APIKey.Reveal(), cfg.LLM.Model,
		cfg.LLM.Timeout, cfg.LLM.ReasoningEffort, cfg.LLM.CostInputPer1M, cfg.LLM.CostOutputPer1M)
	if err != nil {
		return app.Fail("provider.invalid_config", false, err)
	}

	l.Register("provider", func(context.Context) error {
		if !provider.Healthy(model) {
			return errors.New("provider_unavailable")
		}
		return nil
	})
	l.Register("consumers", func(c context.Context) error {
		for _, kind := range bus.Kinds {
			consumer, ok := l.Bus.Consumers[kind]
			if !ok {
				return errors.New("missing_consumer")
			}
			if _, err := consumer.Info(c); err != nil {
				return errors.New("consumer_unavailable")
			}
		}
		return nil
	})
	svc := &engine.Service{Model: model, Bus: l.Bus, Config: limits}
	return engine.RunSandbox(ctx, l.Bus, svc)
}
