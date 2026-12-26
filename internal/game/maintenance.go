package game

import (
	"context"

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Cleanup performs retention and reconciliation without calling AI or Telegram.
func (g *Game) Cleanup(ctx context.Context) {
	g.sweepIntents(ctx)
	expired, err := g.repo.Cleanup(ctx)
	if err != nil {
		metrics.Error("db", "internal")
	}
	if expired > 0 {
		metrics.Questions.WithLabelValues("expired").Add(float64(expired))
	}
}
