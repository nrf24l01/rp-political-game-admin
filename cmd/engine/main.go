package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/provider"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config_error:", err)
		os.Exit(1)
	}
	app.Run("engine", cfg.Logging.Level, func(ctx context.Context, b *bus.Bus, ready func(func(context.Context) bool)) error {
		return run(ctx, b, ready, cfg)
	})
}

func run(ctx context.Context, b *bus.Bus, ready func(func(context.Context) bool), cfg config.File) error {
	timeout := cfg.LLM.Timeout.Std()
	if timeout <= 0 {
		timeout = 240 * time.Second
	}
	metrics.SetCostTariffs(cfg.LLM.CostInputPer1M, cfg.LLM.CostOutputPer1M)
	deadlines := make(map[string]time.Duration, len(cfg.LLM.StageDeadlines))
	for stage, d := range cfg.LLM.StageDeadlines {
		deadlines[stage] = d.Std()
	}
	runtime.ConfigureDeadlines(deadlines)
	apiKey := os.Getenv("LLM_API_KEY")
	if apiKey == "" {
		apiKey = cfg.LLM.APIKey
	}
	model, err := provider.NewConfigured(cfg.LLM.BaseURL, apiKey, cfg.LLM.Model, timeout, cfg.LLM.ReasoningEffort)
	if err != nil {
		return err
	}
	ready(func(c context.Context) bool {
		for _, kind := range bus.Kinds {
			if _, err := b.Consumers[kind].Info(c); err != nil {
				return false
			}
		}
		return true
	})
	return engine.Run(ctx, b, (&engine.Service{Model: model, Bus: b}).Workflow)
}
