package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Cleanup performs bounded retention. It returns the number of expired questions
// for the caller's metric. Each statement is checked.
func (r *Repo) Cleanup(ctx context.Context) (int64, error) {
	if _, err := r.pool.Exec(ctx, `delete from thread_buffer where expires_at<=now()`); err != nil {
		return 0, err
	}
	tag, err := r.pool.Exec(ctx, `delete from question_input where expires_at<=now()`)
	if err != nil {
		return 0, err
	}
	expired := tag.RowsAffected()
	if _, err := r.pool.Exec(ctx, `update job set status='superseded',error_code='expired',updated_at=now()
		where status in ('pending','active') and expires_at<=now()`); err != nil {
		return expired, err
	}
	if _, err := r.pool.Exec(ctx, `update delivery set status='unknown' where status='sending' and started_at<now()-interval '5 minutes'`); err != nil {
		return expired, err
	}
	if _, err := r.pool.Exec(ctx, `update job set status='unknown',updated_at=now() where status='sending' and updated_at<now()-interval '5 minutes'`); err != nil {
		return expired, err
	}
	if _, err := r.pool.Exec(ctx, `update npc_slot set status='unknown' where status='sending' and exists (
		select 1 from delivery d where d.job_id=npc_slot.job_id and d.status='unknown')`); err != nil {
		return expired, err
	}
	if _, err := r.pool.Exec(ctx, `delete from battle_input where (game_id,thread_id,round_no) in (
		select game_id,thread_id,round_no from battle where status='closed' and closed_at<now()-interval '7 days')`); err != nil {
		return expired, err
	}
	if _, err := r.pool.Exec(ctx, `delete from frozen where (thread_id,round_no) in (
		select thread_id,round_no from battle where status='closed' and closed_at<now()-interval '7 days')`); err != nil {
		return expired, err
	}
	return expired, nil
}

// ProjectStats returns database-backed gauges for /metrics.
func (r *Repo) ProjectStats(ctx context.Context) (metrics.ProjectStats, error) {
	var s metrics.ProjectStats
	if err := r.pool.QueryRow(ctx, `select head,ready,config_revision,access_revision from game where id=1`).
		Scan(&s.Head, &s.Ready, &s.ConfigRevision, &s.AccessRevision); err != nil {
		return s, err
	}
	rows, err := r.pool.Query(ctx, `select kind,status,count(*),coalesce(max(extract(epoch from now()-created_at)),0)::float8
		from job group by kind,status order by kind,status`)
	if err != nil {
		return s, err
	}
	jobs, err := collectJobs(rows)
	if err != nil {
		return s, err
	}
	s.Jobs = jobs
	if s.Slots, err = r.slotStats(ctx, `select status,count(*) from npc_slot group by status order by status`); err != nil {
		return s, err
	}
	if s.Battles, err = r.slotStats(ctx, `select status,count(*) from battle group by status order by status`); err != nil {
		return s, err
	}
	if s.Deliveries, err = r.slotStats(ctx, `select status,count(*) from delivery group by status order by status`); err != nil {
		return s, err
	}
	if s.Revisions, err = r.slotStats(ctx, `select origin,count(*) from (
		select distinct on (msg_id) origin from pub_revision where game_id=1 order by msg_id,rev desc) r
		group by origin order by origin`); err != nil {
		return s, err
	}
	err = r.pool.QueryRow(ctx, `select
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

func collectJobs(rows pgx.Rows) ([]metrics.JobStat, error) {
	defer rows.Close()
	var out []metrics.JobStat
	for rows.Next() {
		var j metrics.JobStat
		if err := rows.Scan(&j.Kind, &j.Status, &j.Count, &j.OldestSeconds); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (r *Repo) slotStats(ctx context.Context, sql string) ([]metrics.SlotStat, error) {
	rows, err := r.pool.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []metrics.SlotStat
	for rows.Next() {
		var v metrics.SlotStat
		if err := rows.Scan(&v.Status, &v.Count); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
