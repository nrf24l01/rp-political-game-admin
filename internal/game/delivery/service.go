package delivery

import (
	"context"
	"log/slog"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

// Sender is the outbound transport port. It speaks primitives and reports a
// definite refusal separately from an ambiguous outcome.
type Sender interface {
	Send(ctx context.Context, chat, thread, reply, edit int64, text string, buttons [][]postgres.TelegramButton) (msgID int64, rejected bool, err error)
	Ack(ctx context.Context, id string) error
}

// Service records and delivers recoverable Telegram replies.
type Service struct {
	Repo   *postgres.Repo
	Sender Sender
	BotID  int64
}

// deliverUpdate sends the recorded intents of one update. It runs outside the
// game transaction. A transport failure is an outcome, not a reason to replay
// the update: the row is marked unknown and no blind resend follows.
func (s *Service) DeliverUpdate(ctx context.Context, updateID int64) error {
	items, err := s.Repo.ClaimUpdate(ctx, s.BotID, updateID)
	if err != nil {
		return err
	}
	return s.sendIntents(ctx, items)
}

// DeliverPending retries intents left pending by a crash between commit and the
// first send. It is safe to call repeatedly.
func (s *Service) DeliverPending(ctx context.Context) error {
	items, err := s.Repo.ClaimPending(ctx, 20)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		metrics.TelegramIntents.WithLabelValues("replayed").Add(float64(len(items)))
	}
	return s.sendIntents(ctx, items)
}

func (s *Service) sendIntents(ctx context.Context, items []postgres.ClaimedIntent) error {
	for _, item := range items {
		mode := "reply"
		if item.Edit != 0 {
			mode = "edit"
		}
		msgID, rejected, err := s.Sender.Send(ctx, item.Chat, item.Thread, item.ReplyTo, item.Edit, item.Body, item.Buttons)
		status, code := "sent", ""
		switch {
		case rejected:
			status, code = "rejected", "telegram.rejected"
			metrics.Error("telegram", "rejected")
		case err != nil:
			status, code = "unknown", "telegram.unknown"
			metrics.Error("telegram", "unknown")
			slog.Warn("delivery_unknown", "mode", mode, "chat", item.Chat)
		}
		metrics.Deliveries.WithLabelValues("intent_"+mode, status).Inc()
		if finishErr := s.Repo.FinishIntent(ctx, item.ID, status, msgID, code); finishErr != nil {
			return finishErr
		}
	}
	return nil
}

// sweepIntents marks ambiguous in-flight sends as unknown after a restart.
func (s *Service) Sweep(ctx context.Context) {
	n, err := s.Repo.RecoverStale(ctx, 5*time.Minute)
	if err != nil {
		metrics.Error("db", "internal")
		return
	}
	if n > 0 {
		metrics.TelegramIntents.WithLabelValues("unknown").Add(float64(n))
		slog.Warn("intents_recovered_as_unknown", "count", n)
	}
}
