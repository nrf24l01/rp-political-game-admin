package game

import (
	"context"

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// ProjectStats returns database-backed gauges for /metrics. It contains only
// counts, revisions and ages, never message text or names.
func (g *Game) ProjectStats(ctx context.Context) (metrics.ProjectStats, error) {
	var s metrics.ProjectStats
	if err := g.DB.QueryRow(ctx, `select head,ready,config_revision,access_revision from game where id=1`).
		Scan(&s.Head, &s.Ready, &s.ConfigRevision, &s.AccessRevision); err != nil {
		return s, err
	}
	rows, err := g.DB.Query(ctx, `select kind,status,count(*),coalesce(max(extract(epoch from now()-created_at)),0)::float8 from job group by kind,status order by kind,status`)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var j metrics.JobStat
		if err := rows.Scan(&j.Kind, &j.Status, &j.Count, &j.OldestSeconds); err != nil {
			rows.Close()
			return s, err
		}
		s.Jobs = append(s.Jobs, j)
	}
	rows.Close()
	rows, err = g.DB.Query(ctx, `select status,count(*) from npc_slot group by status order by status`)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var sl metrics.SlotStat
		if err := rows.Scan(&sl.Status, &sl.Count); err != nil {
			rows.Close()
			return s, err
		}
		s.Slots = append(s.Slots, sl)
	}
	rows.Close()
	err = g.DB.QueryRow(ctx, `select
		(select count(*) from bus_outbox where published_at is null),
		(select count(*) from correction),
		(select count(*) from restricted_note where not disabled),
		(select count(*) from question_input),
		(select count(*) from thread_buffer),
		(select count(*) from delivery where status='unknown'),
		(select count(*) from result_inbox where disposition='accepted'),
		(select count(*) from job where status='active')`).
		Scan(&s.OutboxPending, &s.Corrections, &s.ActiveSecrets, &s.PendingQuestions, &s.ThreadBuffer, &s.UnknownDeliveries, &s.AcceptedResults, &s.ActiveAttempts)
	return s, err
}
