package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// BattleRow is the newest round of a thread-bound battle.
type BattleRow struct {
	Thread, Round, No, Cutoff, Version int64
	PartyA, PartyB, Status             string
}

func (r *Repo) BattleByThread(ctx context.Context, tx pgx.Tx, thread int64) (BattleRow, error) {
	var b BattleRow
	err := tx.QueryRow(ctx, `select thread_id,round_no,battle_no,coalesce(cutoff,0),version,coalesce(party_a,''),coalesce(party_b,''),status
		from battle where game_id=1 and thread_id=$1 order by round_no desc limit 1`, thread).
		Scan(&b.Thread, &b.Round, &b.No, &b.Cutoff, &b.Version, &b.PartyA, &b.PartyB, &b.Status)
	return b, err
}

func (r *Repo) NextBattleNo(ctx context.Context, tx pgx.Tx) (int64, error) {
	var no int64
	err := tx.QueryRow(ctx, `select coalesce(max(battle_no),0)+1 from battle where game_id=1`).Scan(&no)
	return no, err
}

func (r *Repo) InsertBattle(ctx context.Context, tx pgx.Tx, thread, round, no int64, a, b, status string) error {
	_, err := tx.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version)
		values(1,$1,$2,$3,nullif($4,''),nullif($5,''),$6,0)`, thread, round, no, a, b, status)
	return err
}

func (r *Repo) PlayerCountryCode(ctx context.Context, tx pgx.Tx, user int64) (string, error) {
	var code string
	err := tx.QueryRow(ctx, `select coalesce(c.code,'') from country c where c.game_id=1 and c.player_id=$1 order by c.code limit 1`, user).Scan(&code)
	return code, err
}

func (r *Repo) RunningBattleJob(ctx context.Context, tx pgx.Tx, thread, round int64) (bool, error) {
	var running bool
	err := tx.QueryRow(ctx, `select exists(select 1 from job where kind='battle' and status in ('pending','active','sending')
		and (meta->>'Thread')::bigint=$1 and (meta->>'Round')::bigint=$2)`, thread, round).Scan(&running)
	return running, err
}

func (r *Repo) BattleInputCount(ctx context.Context, tx pgx.Tx, thread, round int64) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `select count(*) from battle_input where game_id=1 and thread_id=$1 and round_no=$2`, thread, round).Scan(&n)
	return n, err
}

// BattleInputRef pins one exact input revision for a frozen round.
type BattleInputRef struct {
	Msg, Rev int64
	Side     string
}

func (r *Repo) BattleInputRefs(ctx context.Context, tx pgx.Tx, thread, round int64) ([]BattleInputRef, error) {
	rows, err := tx.Query(ctx, `select distinct on (msg_id,part_no) msg_id,rev,side from battle_input
		where game_id=1 and thread_id=$1 and round_no=$2 order by msg_id,part_no,rev desc`, thread, round)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (BattleInputRef, error) {
		var v BattleInputRef
		err := row.Scan(&v.Msg, &v.Rev, &v.Side)
		return v, err
	})
}

func (r *Repo) InsertFrozen(ctx context.Context, tx pgx.Tx, id string, thread, round int64, revisions []byte, day string) error {
	_, err := tx.Exec(ctx, `insert into frozen values($1,$2,$3,$4,$5,'scenario')`, id, thread, round, revisions, day)
	return err
}

func (r *Repo) FreezeBattle(ctx context.Context, tx pgx.Tx, thread, round int64) error {
	_, err := tx.Exec(ctx, `update battle set status='frozen',cutoff=version+1,version=version+1 where game_id=1 and thread_id=$1 and round_no=$2`, thread, round)
	return err
}

func (r *Repo) Revisions(ctx context.Context, tx pgx.Tx) (head, access, config int64, err error) {
	err = tx.QueryRow(ctx, `select head,access_revision,config_revision from game where id=1`).Scan(&head, &access, &config)
	return head, access, config, err
}

// FrozenInput returns the day and exact input revisions of a frozen round.
func (r *Repo) FrozenInput(ctx context.Context, tx pgx.Tx, id string) (string, []byte, error) {
	var day string
	var raw []byte
	err := tx.QueryRow(ctx, `select day::text,revisions from frozen where id=$1`, id).Scan(&day, &raw)
	return day, raw, err
}

// BattleInputPart is the first part of one exact input revision.
type BattleInputPart struct {
	Body, Side       string
	Msg, Rev, Author int64
}

func (r *Repo) BattleInputFirstPart(ctx context.Context, tx pgx.Tx, thread, round, msg, rev int64) (BattleInputPart, error) {
	var p BattleInputPart
	err := tx.QueryRow(ctx, `select body,side,msg_id,rev,author_id from battle_input
		where game_id=1 and thread_id=$1 and round_no=$2 and msg_id=$3 and rev=$4 order by part_no limit 1`,
		thread, round, msg, rev).Scan(&p.Body, &p.Side, &p.Msg, &p.Rev, &p.Author)
	return p, err
}

func (r *Repo) ArbiterNotes(ctx context.Context, tx pgx.Tx, day string, parties []string) ([]string, error) {
	rows, err := tx.Query(ctx, `select body from restricted_note where game_id=1 and not disabled and arbiter
		and start_day<=$1::date and (end_day is null or end_day>=$1::date)
		and (parties && $2::text[]) order by start_day,id,rev`, day, parties)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var body string
		err := row.Scan(&body)
		return body, err
	})
}

func (r *Repo) CloseBattle(ctx context.Context, tx pgx.Tx, thread int64) (int64, error) {
	tag, err := tx.Exec(ctx, `update battle set status='closed',closed_at=now() where game_id=1 and thread_id=$1 and status='open'`, thread)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (r *Repo) BattleVersionStatus(ctx context.Context, tx pgx.Tx, thread, round int64) (version, cutoff int64, status string, err error) {
	err = tx.QueryRow(ctx, `select version,coalesce(cutoff,0),status from battle where game_id=1 and thread_id=$1 and round_no=$2`, thread, round).
		Scan(&version, &cutoff, &status)
	return
}

// InsertBattlePart stores one parsed part of a battle input with its exact revision.
func (r *Repo) InsertBattlePartFull(ctx context.Context, tx pgx.Tx, thread, round, msg, rev, sourceChat int64, part int, side, body string, sent time.Time, edited *time.Time, updateID, author int64) error {
	_, err := tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,sent_at,edited_at,update_id,author_id)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		thread, round, msg, rev, sourceChat, part, side, body, sent, edited, updateID, author)
	return err
}
