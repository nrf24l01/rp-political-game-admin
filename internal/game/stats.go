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
	for _, group := range []struct {
		query string
		dst   *[]metrics.SlotStat
	}{
		{"select status,count(*) from battle group by status order by status", &s.Battles},
		{"select status,count(*) from delivery group by status order by status", &s.Deliveries},
		{"select origin,count(*) from (select distinct on (msg_id) origin from pub_revision where game_id=1 order by msg_id,rev desc) r group by origin order by origin", &s.Revisions},
	} {
		rows, err := g.DB.Query(ctx, group.query)
		if err != nil {
			return s, err
		}
		for rows.Next() {
			var v metrics.SlotStat
			if err := rows.Scan(&v.Status, &v.Count); err != nil {
				rows.Close()
				return s, err
			}
			*group.dst = append(*group.dst, v)
		}
		rows.Close()
	}
	err = g.DB.QueryRow(ctx, `select
		(select count(*) from bus_outbox where published_at is null),
		coalesce((select extract(epoch from now()-min(created_at)) from bus_outbox where published_at is null),0)::float8,
		(select count(*) from correction),
		(select count(*) from restricted_note where not disabled),
		(select count(*) from restricted_note where disabled),
		(select count(*) from question_input),
		coalesce((select extract(epoch from now()-min(created_at)) from question_input),0)::float8,
		(select count(*) from thread_buffer),
		(select count(*) from delivery where status='unknown'),
		(select count(*) from result_inbox where disposition='accepted'),
		(select count(*) from job where status='active'),
		coalesce((select extract(epoch from now()-max(created_at)) from snapshot),0)::float8,
		(select count(*) from pub_revision where voided)`).
		Scan(&s.OutboxPending, &s.OutboxOldest, &s.Corrections, &s.ActiveSecrets, &s.DisabledSecrets,
			&s.PendingQuestions, &s.OldestQuestion, &s.ThreadBuffer, &s.UnknownDeliveries,
			&s.AcceptedResults, &s.ActiveAttempts, &s.SnapshotAgeSeconds, &s.VoidedRevisions)
	return s, err
}
