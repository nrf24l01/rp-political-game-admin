package game

import (
	"context"

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

func (g *Game) TickNPC(ctx context.Context) { g.tickNPC(ctx) }

// Cleanup performs retention and reconciliation without calling AI or Telegram.
func (g *Game) Cleanup(ctx context.Context) {
	g.sweepIntents(ctx)
	_, _ = g.DB.Exec(ctx, `delete from thread_buffer where expires_at<=now()`)
	if tag, err := g.DB.Exec(ctx, `delete from question_input where expires_at<=now()`); err == nil && tag.RowsAffected() > 0 {
		metrics.Questions.WithLabelValues("expired").Add(float64(tag.RowsAffected()))
	}
	_, _ = g.DB.Exec(ctx, `update job set status='superseded',error_code='expired',updated_at=now()
		where status in ('pending','active') and expires_at<=now()`)
	_, _ = g.DB.Exec(ctx, `update delivery set status='unknown' where status='sending' and started_at<now()-interval '5 minutes'`)
	_, _ = g.DB.Exec(ctx, `update job set status='unknown',updated_at=now() where status='sending' and updated_at<now()-interval '5 minutes'`)
	_, _ = g.DB.Exec(ctx, `update npc_slot set status='unknown' where status='sending' and exists (
		select 1 from delivery d where d.job_id=npc_slot.job_id and d.status='unknown')`)
	_, _ = g.DB.Exec(ctx, `delete from battle_input where (game_id,thread_id,round_no) in (
		select game_id,thread_id,round_no from battle where status='closed' and closed_at<now()-interval '7 days')`)
	_, _ = g.DB.Exec(ctx, `delete from frozen where (thread_id,round_no) in (
		select thread_id,round_no from battle where status='closed' and closed_at<now()-interval '7 days')`)
}
