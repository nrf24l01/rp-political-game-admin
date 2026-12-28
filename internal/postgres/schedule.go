package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

func (r *Repo) NPCSeed(ctx context.Context, pool Pool) ([]NPCSeedN, error) {
	// NPC membership is the npc_enabled switch alone; dynamic countries have
	// no npc_order. The duplicated npc_enabled select is collapsed to one.
	rows, err := pool.Query(ctx, `select code,npc_enabled,active,npc_enabled from country
		where game_id=1 and player_id is null and npc_enabled order by code`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (NPCSeedN, error) {
		var s NPCSeedN
		err := row.Scan(&s.Code, &s.Enabled, &s.Active, &s.Enabled)
		return s, err
	})
}

type NPCSeedN struct {
	Code            string
	Order           int
	Active, Enabled bool
}

func (r *Repo) InsertSlot(ctx context.Context, pool Pool, day string, cycle int, code string, due time.Time, status string) error {
	_, err := pool.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status)
		values(1,$1,$2,$3,$4,$5) on conflict do nothing`, day, cycle, code, due, status)
	return err
}

func (r *Repo) ExpireWaitingSlots(ctx context.Context, pool Pool, windowSeconds float64) error {
	_, err := pool.Exec(ctx, `update npc_slot set status='missed' where game_id=1 and status='waiting' and due_at < now() - make_interval(secs => $1)`, windowSeconds)
	return err
}

func (r *Repo) CancelDisabledSlots(ctx context.Context, pool Pool) error {
	_, err := pool.Exec(ctx, `update npc_slot s set status='cancelled' where s.game_id=1 and s.status='waiting'
		and exists (select 1 from country c where c.game_id=s.game_id and c.code=s.country_code
			and (c.player_id is not null or not c.npc_enabled))`)
	return err
}

func (r *Repo) ScheduleEnabled(ctx context.Context, pool Pool) (bool, error) {
	var enabled bool
	err := pool.QueryRow(ctx, `select enabled_at is not null from game where id=1`).Scan(&enabled)
	return enabled, err
}

type DueSlot struct {
	Day, Country string
	Cycle        int
}

func (r *Repo) DueSlots(ctx context.Context, tx pgx.Tx, windowSeconds float64) ([]DueSlot, error) {
	rows, err := tx.Query(ctx, `select local_day::text,cycle,country_code from npc_slot s
		where game_id=1 and status='waiting' and due_at<=now() and due_at>now()-make_interval(secs => $1)
		and exists (select 1 from country c where c.game_id=s.game_id and c.code=s.country_code
			and c.active and c.npc_enabled and c.player_id is null)
		for update skip locked limit 1`, windowSeconds)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (DueSlot, error) {
		var s DueSlot
		err := row.Scan(&s.Day, &s.Cycle, &s.Country)
		return s, err
	})
}

// NPCCountryState reports whether a country is still a free, active NPC country.
type NPCCountryState struct {
	Player     *int64
	Active     bool
	NPCEnabled bool
}

func (r *Repo) NPCCountryState(ctx context.Context, tx pgx.Tx, code string, requireActive bool) (NPCCountryState, error) {
	var s NPCCountryState
	// NPC membership is npc_enabled alone: any ownerless country can host
	// the neural network, including dynamic ones outside the scenario seed.
	q := `select player_id,active,npc_enabled from country where game_id=1 and code=$1`
	if requireActive {
		q += ` and active`
	}
	err := tx.QueryRow(ctx, q, code).Scan(&s.Player, &s.Active, &s.NPCEnabled)
	return s, err
}

func (r *Repo) CancelSlot(ctx context.Context, tx pgx.Tx, day string, cycle int, code string) error {
	_, err := tx.Exec(ctx, `update npc_slot set status='cancelled' where game_id=1 and local_day=$1 and cycle=$2 and country_code=$3`, day, cycle, code)
	return err
}

func (r *Repo) ActivateSlot(ctx context.Context, tx pgx.Tx, day string, cycle int, code string) (int64, error) {
	var generation int64
	err := tx.QueryRow(ctx, `update npc_slot set status='active',generation=generation+1
		where game_id=1 and local_day=$1 and cycle=$2 and country_code=$3 returning generation`, day, cycle, code).Scan(&generation)
	return generation, err
}

func (r *Repo) SetSlotJob(ctx context.Context, tx pgx.Tx, day string, cycle int, code, jobID string) error {
	_, err := tx.Exec(ctx, `update npc_slot set job_id=$4 where game_id=1 and local_day=$1 and cycle=$2 and country_code=$3`, day, cycle, code, jobID)
	return err
}

// PreparedDelivery is the next accepted NPC post ready to send.
type PreparedDelivery struct {
	JobID, Text  string
	Thread, Chat int64
}

func (r *Repo) NextPreparedNPC(ctx context.Context, pool Pool) (PreparedDelivery, error) {
	var d PreparedDelivery
	err := pool.QueryRow(ctx, `select d.job_id,d.public_text,g.events_thread,g.tg_chat from delivery d
		join job j on j.id=d.job_id join game g on g.id=1
		where d.mode='npc' and d.status='prepared' and j.status='accepted' order by d.job_id limit 1`).
		Scan(&d.JobID, &d.Text, &d.Thread, &d.Chat)
	return d, err
}

func (r *Repo) LastPostAt(ctx context.Context, tx pgx.Tx) (*time.Time, error) {
	var last *time.Time
	err := tx.QueryRow(ctx, `select last_post from game where id=1`).Scan(&last)
	return last, err
}

func (r *Repo) CancelSlotAndDeliveryByJob(ctx context.Context, tx pgx.Tx, jobID string) error {
	if _, err := tx.Exec(ctx, `update npc_slot set status='cancelled' where job_id=$1`, jobID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update delivery set status='superseded' where job_id=$1 and status='prepared'`, jobID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `update job set status='superseded',error_code='stale',updated_at=now() where id=$1 and status='accepted'`, jobID)
	return err
}

func (r *Repo) SupersedeNPCDelivery(ctx context.Context, tx pgx.Tx, jobID string) error {
	if _, err := tx.Exec(ctx, `update npc_slot set status='cancelled' where job_id=$1`, jobID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update delivery set status='superseded' where job_id=$1`, jobID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `update job set status='superseded',error_code='stale',updated_at=now() where id=$1`, jobID)
	return err
}

func (r *Repo) ClaimPreparedNPC(ctx context.Context, tx pgx.Tx, jobID string) (bool, error) {
	tag, err := tx.Exec(ctx, `update delivery set status='sending',started_at=now() where job_id=$1 and status='prepared'`, jobID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `update npc_slot set status='sending' where job_id=$1 and status='prepared'`, jobID); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repo) MarkNPCDelivery(ctx context.Context, pool Pool, jobID, status, jobStatus string) error {
	if _, err := pool.Exec(ctx, `update delivery set status=$2 where job_id=$1`, jobID, status); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `update npc_slot set status=$2 where job_id=$1`, jobID, status); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `update job set status=$2,error_code=$3,updated_at=now() where id=$1`, jobID, jobStatus, status)
	return err
}

func (r *Repo) CompleteNPCDelivery(ctx context.Context, tx pgx.Tx, jobID string, msgID int64) error {
	if _, err := tx.Exec(ctx, `update delivery set status='sent',sent_at=now(),tg_msg_ids=array[$2::bigint] where job_id=$1`, jobID, msgID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update npc_slot set status='sent' where job_id=$1`, jobID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update game set last_post=now() where id=1`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `update job set status='done',updated_at=now() where id=$1`, jobID)
	return err
}
