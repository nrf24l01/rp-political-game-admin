package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// WarThread is one bound conflict topic with its newest battle round.
type WarThread struct {
	Thread, Round, No int64
	PartyA, PartyB    string
	Status            string
}

// WarPostRef is one active post linked to the conflict topic.
type WarPostRef struct {
	Msg, Rev int64
	Day      string
}

// WarByThread loads the newest round of one topic. It reports pgx.ErrNoRows
// when the topic was never bound.
func (r *Repo) WarByThread(ctx context.Context, tx pgx.Tx, thread int64) (WarThread, error) {
	var w WarThread
	err := tx.QueryRow(ctx, `select thread_id,round_no,battle_no,coalesce(party_a,''),coalesce(party_b,''),status
		from battle where game_id=1 and thread_id=$1 order by round_no desc limit 1`, thread).
		Scan(&w.Thread, &w.Round, &w.No, &w.PartyA, &w.PartyB, &w.Status)
	return w, err
}

// WarPosts returns the active (newest, not voided) posts of one conflict
// topic, stable chronicle order.
func (r *Repo) WarPosts(ctx context.Context, tx pgx.Tx, thread int64) ([]WarPostRef, error) {
	rows, err := tx.Query(ctx, `select msg_id,rev,game_day::text from (
		select distinct on(msg_id) msg_id,rev,game_day,voided,posted_at from pub_revision
		where game_id=1 and msg_id in (select msg_id from war_post where thread_id=$1)
		order by msg_id,rev desc) p
		where not p.voided order by p.game_day,p.posted_at,p.msg_id`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WarPostRef{}
	for rows.Next() {
		var p WarPostRef
		if err := rows.Scan(&p.Msg, &p.Rev, &p.Day); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// VoidWarPosts archives every active post of the topic: the newest revision
// of each message gets one voided successor. The N fresh seq values are
// reserved atomically through game.head inside the caller's transaction (the
// game row is locked), so the following settlement append can never collide
// on the unique seq. Posts already voided and messages without revisions are
// skipped; history — old revisions and corrections — is never deleted.
// Returns the advanced head.
func (r *Repo) VoidWarPosts(ctx context.Context, tx pgx.Tx, thread int64) (int64, error) {
	// One transaction, one game-row lock (held by the caller): the N seq
	// values reserved through head can never be taken by a concurrent append.
	var head int64
	if err := tx.QueryRow(ctx, `update game set head=head+(
			select count(*) from (
				select distinct on (p.msg_id) p.voided from pub_revision p
				where p.game_id=1 and p.msg_id in (select msg_id from war_post where thread_id=$1)
				order by p.msg_id, p.rev desc) t
			where not t.voided)
		where id=1 returning head`, thread).Scan(&head); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `with targets as (
			select distinct on (p.msg_id) p.msg_id, p.rev, p.game_day, p.posted_at, p.edited_at,
				p.author_id, p.origin, p.body, p.voided, p.country, p.update_id, p.sender_tag, p.dated
			from pub_revision p
			where p.game_id=1 and p.msg_id in (select msg_id from war_post where thread_id=$1)
			order by p.msg_id, p.rev desc
		), active as (
			select * from targets where not voided
		)
		insert into pub_revision(game_id,msg_id,rev,seq,posted_at,edited_at,game_day,author_id,origin,body,voided,country,update_id,sender_tag,dated)
		select 1, a.msg_id, a.rev+1,
			$2 - (select count(*) from active) + row_number() over (order by a.msg_id),
			a.posted_at, a.edited_at, a.game_day, a.author_id, a.origin, a.body, true,
			a.country, a.update_id, a.sender_tag, a.dated
		from active a`, thread, head); err != nil {
		return 0, err
	}
	return head, nil
}

// SetWarClosed marks the newest round of the topic closed.
func (r *Repo) SetWarClosed(ctx context.Context, tx pgx.Tx, thread int64) error {
	_, err := tx.Exec(ctx, `update battle set status='closed',closed_at=now()
		where game_id=1 and thread_id=$1 and status='open'`, thread)
	return err
}
