package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// EnqueueJob stores a job and its outbox event atomically.
func (r *Repo) EnqueueJob(ctx context.Context, tx pgx.Tx, id, kind, dedup, inputID string, expected []byte, bundle string, expires time.Time, generation int64, meta, wire []byte) error {
	_, err := tx.Exec(ctx, `insert into job(id,game_id,kind,dedup,input_id,expected,status,bundle_version,expires_at,generation,meta,wire)
		values($1,1,$2,$3,$4,$5,'pending',$6,$7,$8,$9,$10)`,
		id, kind, dedup, inputID, expected, bundle, expires, generation, meta, wire)
	return err
}

// FailedExtractJob returns the id of the terminal-failed extract job of one
// event revision at the current generation. pgx.ErrNoRows means there is
// nothing to retry: the job does not exist, was already retried or belongs to
// a superseded generation.
func (r *Repo) FailedExtractJob(ctx context.Context, tx pgx.Tx, msg, rev int64) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `select j.id from job j
		where j.game_id=1 and j.kind='extract' and j.dedup=$1 and j.status='failed'
			and j.generation=(select generation from game where id=1)`,
		fmt.Sprintf("E%d.%d", msg, rev)).Scan(&id)
	return id, err
}

// RequeueFailedExtract returns one failed extract job to the pending queue in
// its stored position: the same wire payload is kept, stale attempts are
// invalidated (current_attempt cleared, so an in-flight begin of an old
// attempt goes stale), and the existing outbox event is re-armed so
// PublishOutbox republishes the job. The status guard makes a repeated call
// a no-op error, not a second queue entry.
func (r *Repo) RequeueFailedExtract(ctx context.Context, tx pgx.Tx, jobID string) error {
	tag, err := tx.Exec(ctx, `update job set status='pending',current_attempt=null,failures=0,error_code=null,updated_at=now()
		where id=$1 and kind='extract' and status='failed'`, jobID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	// A fresh event id: PublishOutbox publishes with the event id as the
	// JetStream Nats-Msg-Id, so reusing the consumed id would be deduplicated
	// inside the duplicates window and the requeue would never be delivered.
	_, err = tx.Exec(ctx, `update bus_outbox set event_id=gen_random_uuid(),published_at=null,retry_at=now(),attempts=0,created_at=now() where job_id=$1`, jobID)
	return err
}

// RequeueFailedExtractSilent requeues one failed extract like
// RequeueFailedExtract and additionally clears meta.Notify: a web reprocess
// never arms a Telegram reaction. Everything else — the wire payload, the
// stored position, the meta refs of the cached tail — is preserved.
func (r *Repo) RequeueFailedExtractSilent(ctx context.Context, tx pgx.Tx, jobID string) error {
	tag, err := tx.Exec(ctx, `update job set status='pending',current_attempt=null,failures=0,error_code=null,updated_at=now(),
		meta=jsonb_set(meta,'{Notify}','false'::jsonb)
		where id=$1 and kind='extract' and status='failed'`, jobID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	_, err = tx.Exec(ctx, `update bus_outbox set event_id=gen_random_uuid(),published_at=null,retry_at=now(),attempts=0,created_at=now() where job_id=$1`, jobID)
	return err
}

func (r *Repo) EnqueueOutbox(ctx context.Context, tx pgx.Tx, eventID, jobID, subject string) error {
	_, err := tx.Exec(ctx, `insert into bus_outbox(event_id,job_id,subject) values($1,$2,$3)`, eventID, jobID, subject)
	return err
}

// JobRecord is the locked job row used by the job state machine.
type JobRecord struct {
	Wire       []byte
	Meta       []byte
	Generation int64
	Status     string
	Attempt    string
	Sequence   int64
	Delivery   uint64
	Failures   int
}

func (r *Repo) LockJob(ctx context.Context, tx pgx.Tx, id string) (JobRecord, error) {
	var j JobRecord
	err := tx.QueryRow(ctx, `select wire,meta,generation,status,coalesce(current_attempt::text,''),last_sequence,last_delivery,failures
		from job where id=$1 for update`, id).
		Scan(&j.Wire, &j.Meta, &j.Generation, &j.Status, &j.Attempt, &j.Sequence, &j.Delivery, &j.Failures)
	return j, err
}

func (r *Repo) SetJobStatus(ctx context.Context, tx pgx.Tx, id, status, code string) error {
	_, err := tx.Exec(ctx, `update job set status=$2,error_code=nullif($3,''),updated_at=now() where id=$1`, id, status, code)
	return err
}

func (r *Repo) SetJobStatusAndDropQuestion(ctx context.Context, tx pgx.Tx, id, status, code string) error {
	if err := r.SetJobStatus(ctx, tx, id, status, code); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `delete from question_input where id=(select input_id from job where id=$1)`, id)
	return err
}

func (r *Repo) DeleteQuestionInput(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `delete from question_input where id=$1`, id)
	return err
}

func (r *Repo) ActivateJob(ctx context.Context, tx pgx.Tx, id, attempt, stream string, sequence, delivery uint64) error {
	_, err := tx.Exec(ctx, `update job set status='active',current_attempt=$2,last_stream=$3,last_sequence=$4,last_delivery=$5,updated_at=now() where id=$1`,
		id, attempt, stream, sequence, delivery)
	return err
}

func (r *Repo) IncrementJobFailures(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `update job set failures=failures+1,status='pending',updated_at=now() where id=$1`, id)
	return err
}

func (r *Repo) ResetNPCJobSlot(ctx context.Context, tx pgx.Tx, jobID string) error {
	_, err := tx.Exec(ctx, `update npc_slot set status='waiting',job_id=null where job_id=$1 and due_at>now()`, jobID)
	return err
}

func (r *Repo) SetNPCSlotStatusByJob(ctx context.Context, tx pgx.Tx, jobID, status string) error {
	_, err := tx.Exec(ctx, `update npc_slot set status=$2 where job_id=$1`, jobID, status)
	return err
}

func (r *Repo) SetNPCSlotTerminalByJob(ctx context.Context, tx pgx.Tx, jobID, status string) error {
	_, err := tx.Exec(ctx, `update npc_slot set status=$2 where job_id=$1 and status in ('waiting','prepared','active','sending','unknown')`, jobID, status)
	return err
}

func (r *Repo) InsertResultInbox(ctx context.Context, tx pgx.Tx, resultID, jobID, attemptID string) (bool, error) {
	tag, err := tx.Exec(ctx, `insert into result_inbox(result_id,job_id,attempt_id,disposition) values($1,$2,$3,'superseded') on conflict do nothing`, resultID, jobID, attemptID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (r *Repo) AcceptResultInbox(ctx context.Context, tx pgx.Tx, resultID string) error {
	_, err := tx.Exec(ctx, `update result_inbox set disposition='accepted' where result_id=$1`, resultID)
	return err
}

// Question is a stored private question awaiting an answer workflow.
type Question struct {
	Chat, Thread, User int64
	Text               string
	Expires            time.Time
}

func (r *Repo) QuestionByID(ctx context.Context, tx pgx.Tx, id string) (Question, error) {
	var q Question
	err := tx.QueryRow(ctx, `select body,chat_id,thread_id,user_id,expires_at from question_input where id=$1`, id).
		Scan(&q.Text, &q.Chat, &q.Thread, &q.User, &q.Expires)
	return q, err
}

func (r *Repo) QuestionTarget(ctx context.Context, tx pgx.Tx, id string) (chat, thread int64, err error) {
	err = tx.QueryRow(ctx, `select chat_id,coalesce(thread_id,0) from question_input where id=$1`, id).Scan(&chat, &thread)
	return
}

func (r *Repo) LatestSnapshotFacts(ctx context.Context, tx pgx.Tx) ([]byte, error) {
	var world []byte
	err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 order by seq desc limit 1`).Scan(&world)
	return world, err
}

// PrepareNPCDelivery marks the slot prepared and stores the public body.
func (r *Repo) PrepareNPCDelivery(ctx context.Context, tx pgx.Tx, jobID, text string) (int64, error) {
	tag, err := tx.Exec(ctx, `update npc_slot set status='prepared' where game_id=1 and job_id=$1 and status in ('waiting','prepared','active')`, jobID)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `insert into delivery(job_id,mode,status,public_text) values($1,'npc','prepared',$2)
		on conflict(job_id) do update set status='prepared',public_text=excluded.public_text`, jobID, text)
	return tag.RowsAffected(), err
}

func (r *Repo) InsertPreparedDelivery(ctx context.Context, tx pgx.Tx, jobID, mode string) error {
	_, err := tx.Exec(ctx, `insert into delivery(job_id,mode,status,public_text,started_at) values($1,$2,'prepared',null,now())
		on conflict(job_id) do nothing`, jobID, mode)
	return err
}

func (r *Repo) MarkDeliverySending(ctx context.Context, tx pgx.Tx, jobID string) error {
	_, err := tx.Exec(ctx, `update delivery set status='sending',started_at=coalesce(started_at,now()) where job_id=$1 and status='prepared'`, jobID)
	return err
}

// FinishDelivery stores the delivery outcome and job status.
func (r *Repo) FinishDelivery(ctx context.Context, tx pgx.Tx, jobID, status, jobStatus string, ids []int64) error {
	if _, err := tx.Exec(ctx, `update delivery set status=$2,tg_msg_ids=coalesce($3::bigint[],'{}'),sent_at=now() where job_id=$1`, jobID, status, ids); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `update job set status=$2,updated_at=now() where id=$1`, jobID, jobStatus)
	return err
}

func (r *Repo) QuestionAge(ctx context.Context, tx pgx.Tx, id string) (float64, error) {
	var age float64
	err := tx.QueryRow(ctx, `select coalesce(extract(epoch from now()-created_at),0)::float8 from question_input where id=$1`, id).Scan(&age)
	return age, err
}

func (r *Repo) InputDeliveryState(ctx context.Context, tx pgx.Tx, jobID string) (string, string, int64, int64, int64, error) {
	var country, status string
	var snapshot, access, config int64
	err := tx.QueryRow(ctx, `select s.country_code,s.status,coalesce((j.expected->>'snapshot')::bigint,0),
		coalesce((j.expected->>'access_revision')::bigint,0),coalesce((j.expected->>'config_revision')::bigint,0)
		from npc_slot s join job j on j.id=s.job_id where j.id=$1`, jobID).
		Scan(&country, &status, &snapshot, &access, &config)
	return country, status, snapshot, access, config, err
}

type OutgoingEvent struct {
	Event, Subject string
	Wire           []byte
}

func (r *Repo) OutgoingEvents(ctx context.Context, limit int) ([]OutgoingEvent, error) {
	rows, err := r.pool.Query(ctx, `SELECT event_id::text AS event, subject, wire FROM bus_outbox b
		JOIN job j ON j.id=b.job_id WHERE published_at IS NULL AND retry_at<=now()
		ORDER BY b.created_at,j.id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (OutgoingEvent, error) {
		var e OutgoingEvent
		err := row.Scan(&e.Event, &e.Subject, &e.Wire)
		return e, err
	})
}

func (r *Repo) MarkPublished(ctx context.Context, eventID string) error {
	_, err := r.pool.Exec(ctx, `UPDATE bus_outbox SET published_at=now() WHERE event_id=$1::text::uuid`, eventID)
	return err
}

func (r *Repo) DeferOutbox(ctx context.Context, eventID string) error {
	_, err := r.pool.Exec(ctx, `UPDATE bus_outbox SET attempts=attempts+1,retry_at=now()+least(60,1<<least(6,attempts))*interval '1 second'
		WHERE event_id=$1::text::uuid`, eventID)
	return err
}
