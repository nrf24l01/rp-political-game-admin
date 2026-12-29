package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// This file owns the intake of war-conflict publications: the conflict
// candidate check that gates the date probe, the conflict links of accepted
// events and the buffer reads that /bind_war needs before its transaction.

// LinkWarPost binds one accepted public event to its conflict topic once:
// an edit of the same message never creates a second link.
func (r *Repo) LinkWarPost(ctx context.Context, tx pgx.Tx, thread, msg int64) error {
	_, err := tx.Exec(ctx, `insert into war_post(thread_id,msg_id) values($1,$2) on conflict do nothing`, thread, msg)
	return err
}

// BufferedWarItems reads the private buffer of one topic without any lock
// and without writing: /bind_war needs the bodies before its transaction
// only to resolve their signature dates. The stored body is the newest
// edit the buffer kept.
func (r *Repo) BufferedWarItems(ctx context.Context, q Pool, thread int64) ([]BufferItem, error) {
	rows, err := q.Query(ctx, `select msg_id,author_id,body,sender_tag,sent_at,coalesce(edited_at,sent_at),update_id from thread_buffer
		where game_id=1 and thread_id=$1 and expires_at>now() order by sent_at,msg_id`, thread)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (BufferItem, error) {
		var b BufferItem
		err := row.Scan(&b.Msg, &b.Author, &b.Body, &b.SenderTag, &b.Sent, &b.Edited, &b.Update)
		return b, err
	})
}

// DeleteBufferedWarItem removes exactly one buffered message after it was
// accepted as a dated event; a message without a verified date stays
// buffered and is retried by the next authorized bind.
func (r *Repo) DeleteBufferedWarItem(ctx context.Context, tx pgx.Tx, thread, msg int64) error {
	_, err := tx.Exec(ctx, `delete from thread_buffer where game_id=1 and thread_id=$1 and msg_id=$2`, thread, msg)
	return err
}

// WarBuffered is one buffered message together with the verdict of its
// out-of-band date probe. A probe failure never deletes the message.
type WarBuffered struct {
	Item BufferItem
	Day  string
	Err  error
}

// WarPost is one accepted public post of a conflict topic, ready for the
// atomic append: one dated chronicle event, one conflict link and the
// author's вводная, all in one transaction.
type WarPost struct {
	Chat                      int64
	Thread, Msg, User, Update int64
	Body, Tag, AuthorName     string
	Sent, Edited              time.Time
	Topic, Day                string
}

// WarLinkThreads returns the conflict topics of the given accepted events.
func (r *Repo) WarLinkThreads(ctx context.Context, tx pgx.Tx, msgs []int64) (map[int64]int64, error) {
	out := make(map[int64]int64, len(msgs))
	if len(msgs) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `select msg_id,thread_id from war_post where msg_id = any($1)`, msgs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var msg, thread int64
		if err := rows.Scan(&msg, &thread); err != nil {
			return nil, err
		}
		out[msg] = thread
	}
	return out, rows.Err()
}
