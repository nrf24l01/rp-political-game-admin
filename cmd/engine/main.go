package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	js "github.com/nats-io/nats.go/jetstream"

	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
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

	// The provider HTTP journal is forwarded over the closed NATS subject; a
	// write failure is diagnosed locally and never re-invokes the model.
	var journal sync.WaitGroup
	model, err := provider.NewConfigured(cfg.LLM.BaseURL, cfg.LLM.APIKey.Reveal(), cfg.LLM.Model,
		cfg.LLM.Timeout, cfg.LLM.ReasoningEffort, cfg.LLM.CostInputPer1M, cfg.LLM.CostOutputPer1M,
		llmlogSink(l.Bus, &journal))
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
	// Background journal delivery outlives the model calls that spawned it:
	// shutdown waits for it within the bounded grace period.
	l.OnShutdown(waitJournal(&journal))
	svc := &engine.Service{Model: model, Bus: l.Bus, Config: limits, Journal: provider.JournalOf(model)}
	return engine.RunSandbox(ctx, l.Bus, svc)
}

// waitJournal blocks until every pending journal delivery finished, bounded by
// the shutdown context. A delivery that misses the grace period is abandoned:
// the journal is best-effort and must never hold up the shutdown.
func waitJournal(wg *sync.WaitGroup) func(context.Context) error {
	return func(ctx context.Context) error {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return nil
	}
}

// llmlogSink publishes journal records to the game process through the
// closed JetStream workqueue. Every message carries a stable id (the attempt
// id, its phase and its part), so a limited number of publish retries
// deduplicates in the broker and a restart of game never loses already
// published entries. The work runs off the engine loop under a context
// detached from the HTTP call: the caller's context is canceled the moment
// the model call returns, while the journal delivery still has to happen.
// A journal failure never blocks or repeats a model call.
func llmlogSink(b *bus.Bus, wg *sync.WaitGroup) llmlog.Sink {
	return func(ctx context.Context, payload any) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			publishJournal(ctx, b, payload)
		}()
	}
}

// journalPhase names the stage of a record inside its message id: the begin
// and the finish of one attempt, and their body chunks, must never share an
// id, or the broker's duplicate window suppresses the finish (and the finish
// chunks) and the journal row stays incomplete forever.
func journalPhase(r llmlog.Record) string {
	if r.FinishedAt == nil {
		return "begin"
	}
	return "finish"
}

func publishJournal(ctx context.Context, b *bus.Bus, payload any) {
	defer func() {
		if r := recover(); r != nil {
			llmlog.LogFailure(fmt.Errorf("journal panic: %v", r))
		}
	}()
	if b == nil || b.NC == nil || !b.NC.IsConnected() {
		llmlog.LogFailure(errors.New("bus unavailable"))
		return
	}
	// The delivery outlives the model call that produced it: the caller's
	// context is canceled the moment the HTTP exchange ends, while this
	// publish still has to happen. Values carry over, cancellation does not.
	ctx = context.WithoutCancel(ctx)
	// Oversized bodies travel as ordered chunks; the consumer assembles them.
	record, ok := payload.(llmlog.Record)
	if !ok {
		return
	}
	phase := journalPhase(record)
	payloads, err := llmlog.SplitRecord(record)
	if err != nil {
		llmlog.LogFailure(err)
		return
	}
	for i, payload := range payloads {
		raw, err := json.Marshal(payload)
		if err != nil {
			llmlog.LogFailure(err)
			return
		}
		var id string
		if i == 0 {
			id = record.AttemptID + "/meta/" + phase
		} else if c, ok := payload.(llmlog.Chunk); ok {
			id = c.AttemptID + "/" + phase + "/" + c.Field + "/" + strconv.Itoa(c.Part)
		} else {
			id = record.AttemptID + "/" + strconv.Itoa(i)
		}
		// Limited retries of the same encoded payload: no regeneration, and
		// the message id makes repeated publishes idempotent.
		var pubErr error
		for attempt := 0; attempt < 3; attempt++ {
			pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			var ack *js.PubAck
			ack, pubErr = b.JS.Publish(pctx, bus.LLMLogSubject, raw, js.WithMsgID(id), js.WithExpectStream(bus.LLMLog))
			cancel()
			if pubErr == nil {
				if ack.Stream != bus.LLMLog || ack.Sequence == 0 {
					pubErr = errors.New("invalid_llmlog_ack")
				}
				break
			}
			select {
			case <-ctx.Done():
				llmlog.LogFailure(pubErr)
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		if pubErr != nil {
			llmlog.LogFailure(pubErr)
			return
		}
	}
}
