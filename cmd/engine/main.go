package main

import (
	"context"
	"os"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/provider"
)

func main() { app.Run("engine", run) }

func run(ctx context.Context, b *bus.Bus, ready func(func(context.Context) bool)) error {
	model, err := provider.New(
		app.Env("LLM_BASE_URL", "https://api.openai.com/v1"),
		os.Getenv("LLM_API_KEY"),
		app.Env("LLM_MODEL", "gpt-4o-mini"),
		90*time.Second,
	)
	if err != nil {
		return err
	}
	ready(func(c context.Context) bool {
		_, err := b.Consumers[bus.Extract].Info(c)
		return err == nil
	})
	return engine.Run(ctx, b, (&engine.Service{Model: model, Bus: b}).Workflow)
}
