package game

import (
	"context"

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// ProjectStats returns database-backed gauges for /metrics. All SQL lives in
// internal/postgres; this method only supplies the collector.
func (g *Game) ProjectStats(ctx context.Context) (metrics.ProjectStats, error) {
	return g.repo.ProjectStats(ctx)
}
