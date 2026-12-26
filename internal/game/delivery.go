package game

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
)

// deliverUpdate sends the recorded intents of one update. It runs outside the
// game transaction. A transport failure is an outcome, not a reason to replay
// the update: the row is marked unknown and no blind resend follows.
func (g *Game) deliverUpdate(ctx context.Context, updateID int64) error {
	items, err := g.repo.ClaimUpdate(ctx, g.Config.BotID, updateID)
	if err != nil {
		return err
	}
	return g.sendIntents(ctx, items)
}

// DeliverPending retries intents left pending by a crash between commit and the
// first send. It is safe to call repeatedly.
func (g *Game) DeliverPending(ctx context.Context) error {
	items, err := g.repo.ClaimPending(ctx, 20)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		metrics.TelegramIntents.WithLabelValues("replayed").Add(float64(len(items)))
	}
	return g.sendIntents(ctx, items)
}

func (g *Game) sendIntents(ctx context.Context, items []postgres.ClaimedIntent) error {
	for _, item := range items {
		mode := "reply"
		if item.Edit != 0 {
			mode = "edit"
		}
		msg, err := g.Messenger.Send(ctx, telegram.Out{
			Chat: item.Chat, Thread: item.Thread, Reply: item.ReplyTo, Edit: item.Edit, Text: item.Body,
		})
		status, code := "sent", ""
		switch {
		case errors.Is(err, telegram.ErrRejected):
			status, code = "rejected", "telegram.rejected"
			metrics.Error("telegram", "rejected")
		case err != nil:
			status, code = "unknown", "telegram.unknown"
			metrics.Error("telegram", "unknown")
			slog.Warn("delivery_unknown", "mode", mode, "chat", item.Chat)
		}
		metrics.Deliveries.WithLabelValues("intent_"+mode, status).Inc()
		if finishErr := g.repo.FinishIntent(ctx, item.ID, status, msg.ID, code); finishErr != nil {
			return finishErr
		}
	}
	return nil
}

// sweepIntents marks ambiguous in-flight sends as unknown after a restart.
func (g *Game) sweepIntents(ctx context.Context) {
	n, err := g.repo.RecoverStale(ctx, 5*time.Minute)
	if err != nil {
		metrics.Error("db", "internal")
		return
	}
	if n > 0 {
		metrics.TelegramIntents.WithLabelValues("unknown").Add(float64(n))
		slog.Warn("intents_recovered_as_unknown", "count", n)
	}
}
