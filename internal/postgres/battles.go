package postgres

import (
	"context"
	"encoding/json"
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

// RoundAuthors returns every real author with text in the topic: the
// buffered messages and the stored battle inputs, stable order.
func (r *Repo) RoundAuthors(ctx context.Context, tx pgx.Tx, thread int64) ([]int64, error) {
	rows, err := tx.Query(ctx, `select author_id from (
		select author_id from battle_input where game_id=1 and thread_id=$1
		union select author_id from thread_buffer where game_id=1 and thread_id=$1
	) a where a.author_id>0 order by a.author_id`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// AuthorHistoricalTags returns the distinct historical sender tags one
// author arrived with in the topic — in the buffer and in the stored
// inputs alike, stable order.
func (r *Repo) AuthorHistoricalTags(ctx context.Context, tx pgx.Tx, thread, author int64) ([]string, error) {
	rows, err := tx.Query(ctx, `select distinct sender_tag from (
		select sender_tag from thread_buffer where game_id=1 and thread_id=$1 and author_id=$2 and sender_tag<>''
		union select sender_tag from battle_input where game_id=1 and thread_id=$1 and author_id=$2 and sender_tag<>''
	) t order by sender_tag`, thread, author)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		out = append(out, tag)
	}
	return out, rows.Err()
}

// RedistributeUnknown reassigns the stored unknown inputs of a battle to
// the sides through the real player assignment of their authors. It runs
// once the two sides are decided; a bound side is never touched.
// RedistributeUnknown reassigns the stored unknown inputs of a battle to
// the decided sides: first through the real player assignment of their
// authors, then through the historical sender tags they arrived with. A
// bound side is never touched; the historical tag is never overwritten by
// a current hint.
// RedistributeUnknown reassigns the stored unknown inputs of the current
// open round to the decided sides, through the real player assignment of
// their authors. Frozen and past rounds are never touched.
func (r *Repo) RedistributeUnknown(ctx context.Context, tx pgx.Tx, thread int64, a, b string) (int64, error) {
	tag, err := tx.Exec(ctx, `update battle_input bi set side = case c.code when $2 then 'A' when $3 then 'B' end
		from country c, battle bt
		where bi.game_id=1 and bi.thread_id=$1 and bi.side='unknown'
		  and bt.game_id=1 and bt.thread_id=$1 and bt.round_no=bi.round_no and bt.status='open'
		  and c.game_id=1 and c.player_id=bi.author_id and c.code in ($2,$3)`, thread, a, b)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// UnknownTaggedInput is one stored unknown input with its historical tag
// and the author's real assignment; both travel so a conflicting author is
// never assigned by guesswork.
type UnknownTaggedInput struct {
	Thread, Round, Msg, Rev int64
	Part                    int
	SenderTag, Assigned     string
}

// UnknownTaggedInputs lists the stored unknown inputs of the current open
// round that arrived with a historical sender tag, stable order. Frozen
// and past rounds are excluded.
func (r *Repo) UnknownTaggedInputs(ctx context.Context, tx pgx.Tx, thread int64) ([]UnknownTaggedInput, error) {
	rows, err := tx.Query(ctx, `select bi.thread_id,bi.round_no,bi.msg_id,bi.rev,bi.part_no,bi.sender_tag,
			coalesce((select c.code from country c where c.game_id=1 and c.player_id=bi.author_id limit 1),'')
		from battle_input bi, battle bt
		where bi.game_id=1 and bi.thread_id=$1 and bi.side='unknown' and bi.sender_tag<>''
		  and bt.game_id=1 and bt.thread_id=bi.thread_id and bt.round_no=bi.round_no and bt.status='open'
		order by bi.sent_at,bi.source_chat,bi.msg_id,bi.part_no`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnknownTaggedInput
	for rows.Next() {
		var v UnknownTaggedInput
		if err := rows.Scan(&v.Thread, &v.Round, &v.Msg, &v.Rev, &v.Part, &v.SenderTag, &v.Assigned); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetInputSide pins the decided side of one stored input of the current
// open round; the exact revision and part are addressed. Frozen and past
// rounds never change.
func (r *Repo) SetInputSide(ctx context.Context, tx pgx.Tx, thread, round, msg, rev int64, part int, side string) error {
	_, err := tx.Exec(ctx, `update battle_input bi set side=$6
		from battle bt
		where bi.game_id=1 and bi.thread_id=$1 and bi.round_no=$2 and bi.msg_id=$3 and bi.rev=$4
		  and bi.part_no=$5 and bi.side='unknown'
		  and bt.game_id=1 and bt.thread_id=bi.thread_id and bt.round_no=bi.round_no and bt.status='open'`,
		thread, round, msg, rev, part, side)
	return err
}

// UpdateParties stores the sides of a bound battle. A side already bound is
// never overwritten: repeated /bind_war on the same topic is idempotent and
// keeps the first trusted decision.
func (r *Repo) UpdateParties(ctx context.Context, tx pgx.Tx, thread int64, a, b string) error {
	_, err := tx.Exec(ctx, `update battle set party_a=coalesce(nullif(party_a,''),nullif($2,'')),
		party_b=coalesce(nullif(party_b,''),nullif($3,''))
		where game_id=1 and thread_id=$1 and round_no=(select max(round_no) from battle where game_id=1 and thread_id=$1)`,
		thread, a, b)
	return err
}

// SetParties overwrites both sides of one exact round: the host's
// «Изменить стороны» confirmation. Unlike UpdateParties (the idempotent
// auto-fill of a repeated /bind_war) it replaces an existing choice, and
// it never touches a different round than the one the wizard was opened
// for.
func (r *Repo) SetParties(ctx context.Context, tx pgx.Tx, thread, round int64, a, b string) error {
	_, err := tx.Exec(ctx, `update battle set party_a=nullif($2,''), party_b=nullif($3,'')
		where game_id=1 and thread_id=$1 and round_no=$4`,
		thread, a, b, round)
	return err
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

// BattleSnapshotPart is one part of one stored input revision of a
// calculation snapshot, with the real event day of that exact message: the
// game_day of the matching pub_revision row, falling back to the arrival
// date for legacy inputs that never published.
type BattleSnapshotPart struct {
	Body, Side string
	Msg, Rev   int64
	Part       int
	Day        string
}

// BattleInputSnapshot lists every part of the latest revision of every
// stored input of one round, stable order: the full text of each message
// travels, nothing is dropped and nothing is duplicated. An input without
// a published revision (legacy) and an undated input carry no date: the
// calculation has no day of its own, and the current day is never
// substituted. Deleted (voided) inputs leave the composition.
func (r *Repo) BattleInputSnapshot(ctx context.Context, tx pgx.Tx, thread, round int64) ([]BattleSnapshotPart, error) {
	rows, err := tx.Query(ctx, `select bi.msg_id,bi.rev,bi.part_no,bi.side,bi.body,
			coalesce(pr.game_day::text, '')
		from battle_input bi
		left join pub_revision pr on pr.game_id=1 and pr.msg_id=bi.msg_id and pr.rev=bi.rev
		where bi.game_id=1 and bi.thread_id=$1 and bi.round_no=$2
		  and bi.rev=(select max(bi2.rev) from battle_input bi2
			where bi2.game_id=1 and bi2.thread_id=$1 and bi2.round_no=$2 and bi2.msg_id=bi.msg_id)
		  and not exists (select 1 from pub_revision pv where pv.game_id=bi.game_id
			and pv.msg_id=bi.msg_id and pv.rev>=bi.rev and pv.voided)
		order by bi.msg_id,bi.part_no`, thread, round)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BattleSnapshotPart
	for rows.Next() {
		var v BattleSnapshotPart
		if err := rows.Scan(&v.Msg, &v.Rev, &v.Part, &v.Side, &v.Body, &v.Day); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// InsertFrozen stores one immutable calculation snapshot: the full round and
// the initiator, pinned at click time.
func (r *Repo) InsertFrozen(ctx context.Context, tx pgx.Tx, id string, thread, round int64, revisions []byte, day string) error {
	_, err := tx.Exec(ctx, `insert into frozen values($1,$2,$3,$4,$5,'scenario')`, id, thread, round, revisions, day)
	return err
}

// FrozenExists tells whether the snapshot a job carries is still there: the
// check runs both at enqueue and at job start.
func (r *Repo) FrozenExists(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `select exists(select 1 from frozen where id=$1)`, id).Scan(&ok)
	return ok, err
}

// PinnedWorld returns the newest world snapshot seq not ahead of the ready
// counter: the battle calculation reads exactly this world projection,
// never the still-building head. The second result tells whether any
// snapshot exists at all (seq 0 is a legitimate projection).
func (r *Repo) PinnedWorld(ctx context.Context, tx pgx.Tx, ready int64) (int64, bool, error) {
	var seq int64
	err := tx.QueryRow(ctx, `select coalesce(max(seq),-1) from snapshot where game_id=1 and seq<=$1`, ready).Scan(&seq)
	if err != nil || seq < 0 {
		return 0, false, err
	}
	return seq, true, nil
}

// WorldSnapshotExists tells whether the exact world snapshot a job expects
// is already materialized.
func (r *Repo) WorldSnapshotExists(ctx context.Context, tx pgx.Tx, seq int64) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `select exists(select 1 from snapshot where game_id=1 and seq=$1)`, seq).Scan(&ok)
	return ok, err
}

// FrozenInitiator returns the initiator pinned inside the snapshot object;
// legacy array snapshots (no initiator) resolve to zero and fall back to
// the stored battle initiator.
func (r *Repo) FrozenInitiator(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `select revisions->>'initiator' from frozen where id=$1`, id).Scan(&raw)
	if err != nil || len(raw) == 0 {
		return 0, err
	}
	// ->>'initiator' is the scalar text of the pinned value; a missing key
	// (legacy snapshot) scans as null and keeps the zero.
	var initiator int64
	if err := json.Unmarshal(raw, &initiator); err != nil {
		return 0, err
	}
	return initiator, nil
}

// FreezeBattle retired: the calculation never freezes the round, so the
// method is gone; the name lives on only in the service-level Freeze API.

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

// InsertBattlePart stores one parsed part of a battle input with its exact
// revision. The explicit flag marks a host's own side decision (a trusted
// [A]/[B] label, /a or /b, the admin вводная): it survives a side change.
func (r *Repo) InsertBattlePartFull(ctx context.Context, tx pgx.Tx, thread, round, msg, rev, sourceChat int64, part int, side, body string, sent time.Time, edited *time.Time, updateID, author int64, senderTag string, explicit bool) error {
	_, err := tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,sender_tag,explicit_side,sent_at,edited_at,update_id,author_id)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		thread, round, msg, rev, sourceChat, part, side, body, senderTag, explicit, sent, edited, updateID, author)
	return err
}

// ResetAutoSides returns the previously auto-distributed sides of the
// current open round to «unknown», so the new parties reassign them from
// scratch. The host's explicit markings (explicit_side, side=admin) are
// never touched; past rounds are excluded.
func (r *Repo) ResetAutoSides(ctx context.Context, tx pgx.Tx, thread int64) (int64, error) {
	tag, err := tx.Exec(ctx, `update battle_input bi set side='unknown'
		from battle bt
		where bi.game_id=1 and bi.thread_id=$1 and bi.side in ('A','B') and not bi.explicit_side
		  and bt.game_id=1 and bt.thread_id=bi.thread_id and bt.round_no=bi.round_no
		  and bt.round_no=(select max(round_no) from battle where game_id=1 and thread_id=$1)
		  and bt.status='open'`, thread)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// CatalogName is one catalog title or alias with its entry code.
type CatalogName struct{ Code, Name string }

// CatalogNames returns every title and alias of the catalog, stable order.
// Aliases may be multi-word phrases; the battle side resolver matches them
// against the topic title.
func (r *Repo) CatalogNames(ctx context.Context, tx pgx.Tx) ([]CatalogName, error) {
	rows, err := tx.Query(ctx, `select code, name from (
		select code, title as name from country_title
		union all
		select code, a as name from country_title, unnest(aliases) as a
	) t where name<>'' order by name, code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogName
	for rows.Next() {
		var n CatalogName
		if err := rows.Scan(&n.Code, &n.Name); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
