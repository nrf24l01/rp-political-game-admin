package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Intent is one Telegram message the transaction wants to deliver. The body is
// application-generated text only; private model answers never enter this table.
type Intent struct {
	Chat, Thread, ReplyTo, Edit int64
	Body                        string
	// Buttons is an optional keyboard; it survives the commit so a menu
	// sent through the Handle path keeps its buttons.
	Buttons [][]TelegramButton
}

// TelegramButton is one keyboard button of an intent: label and callback data.
type TelegramButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

// ClaimedIntent is a ready-to-send row owned by this process.
type ClaimedIntent struct {
	ID      string
	Chat    int64
	Thread  int64
	ReplyTo int64
	Edit    int64
	Body    string
	Buttons [][]TelegramButton
}

// AddIntents records delivery intents inside the caller's transaction. The
// unique key makes a repeated update idempotent.
func (r *Repo) AddIntents(ctx context.Context, tx pgx.Tx, botID, updateID int64, items []Intent) error {
	for i, it := range items {
		buttons, err := json.Marshal(it.Buttons)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into delivery_intent
			(id,bot_id,update_id,ordinal,chat_id,thread_id,reply_to,edit_msg,body,buttons,status)
			values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,'pending') on conflict do nothing`,
			uuid.NewString(), botID, updateID, i+1, it.Chat, it.Thread, it.ReplyTo, it.Edit, it.Body, string(buttons)); err != nil {
			return err
		}
	}
	return nil
}

// ClaimUpdate claims every still-pending intent of one Telegram update in
// ordinal order. A row moves to sending before any network call.
func (r *Repo) ClaimUpdate(ctx context.Context, botID, updateID int64) ([]ClaimedIntent, error) {
	rows, err := r.pool.Query(ctx, `with claimed as (
		select id from delivery_intent
		where bot_id=$1 and update_id=$2 and status='pending'
		order by ordinal for update skip locked
	)
	update delivery_intent d set status='sending',attempts=attempts+1,updated_at=now()
	from claimed c where d.id=c.id
	returning d.id::text,d.chat_id,d.thread_id,d.reply_to,d.edit_msg,d.body,d.buttons`, botID, updateID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ClaimedIntent, error) {
		var c ClaimedIntent
		var buttons []byte
		err := row.Scan(&c.ID, &c.Chat, &c.Thread, &c.ReplyTo, &c.Edit, &c.Body, &buttons)
		if err == nil && len(buttons) > 0 {
			err = json.Unmarshal(buttons, &c.Buttons)
		}
		return c, err
	})
}

// ClaimPending claims up to limit pending intents regardless of update, used to
// replay after a restart.
func (r *Repo) ClaimPending(ctx context.Context, limit int) ([]ClaimedIntent, error) {
	rows, err := r.pool.Query(ctx, `with claimed as (
		select id from delivery_intent
		where status='pending'
		order by created_at for update skip locked limit $1
	)
	update delivery_intent d set status='sending',attempts=attempts+1,updated_at=now()
	from claimed c where d.id=c.id
	returning d.id::text,d.chat_id,d.thread_id,d.reply_to,d.edit_msg,d.body,d.buttons`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ClaimedIntent, error) {
		var c ClaimedIntent
		var buttons []byte
		err := row.Scan(&c.ID, &c.Chat, &c.Thread, &c.ReplyTo, &c.Edit, &c.Body, &buttons)
		if err == nil && len(buttons) > 0 {
			err = json.Unmarshal(buttons, &c.Buttons)
		}
		return c, err
	})
}

// FinishIntent records the outcome of one send.
func (r *Repo) FinishIntent(ctx context.Context, id, status string, messageID int64, code string) error {
	var msg *int64
	if messageID > 0 {
		msg = &messageID
	}
	_, err := r.pool.Exec(ctx, `update delivery_intent
		set status=$2,tg_msg_id=$3,error_code=nullif($4,''),updated_at=now() where id=$1::text::uuid`,
		id, status, msg, code)
	return err
}

// RecoverStale marks sends that never reported an outcome as unknown. A blind
// resend after an ambiguous send is forbidden.
func (r *Repo) RecoverStale(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := r.pool.Exec(ctx, `update delivery_intent set status='unknown',error_code='stale_sending',updated_at=now()
		where status='sending' and updated_at < now() - make_interval(secs => $1)`, olderThan.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// OldestPending returns how long the oldest unsent intent has waited, in seconds.
func (r *Repo) OldestPending(ctx context.Context) (float64, error) {
	var age float64
	err := r.pool.QueryRow(ctx, `select coalesce(extract(epoch from now()-min(created_at)),0)::float8
		from delivery_intent where status in ('pending','sending')`).Scan(&age)
	return age, err
}
