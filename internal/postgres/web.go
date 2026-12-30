// Queries for the web admin UI. Plain pgx like the rest of the package; sqlc
// does not cover these yet, so the file keeps the repo's hand-written style.
package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

// TagRow is one tag→country/player binding.
type TagRow struct {
	Tag      string
	PlayerID int64
	Country  string
	AuthorID int64
	Source   string
	Manual   bool
	SetAt    time.Time
}

func (r *Repo) ActiveTags(ctx context.Context, tx pgx.Tx) ([]TagRow, error) {
	rows, err := tx.Query(ctx, `select tag, player_id, coalesce(country,''), coalesce(author_id,0), source, manual, set_at
		from player_tag where game_id=1 and active order by tag`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagRow{}
	for rows.Next() {
		var t TagRow
		if err := rows.Scan(&t.Tag, &t.PlayerID, &t.Country, &t.AuthorID, &t.Source, &t.Manual, &t.SetAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetTag deactivates the previous binding of the tag and stores the new one
// with who changed it, so the historical owner stays reconstructable.
func (r *Repo) SetTag(ctx context.Context, tx pgx.Tx, tag, country string, player, setBy int64, source string) error {
	_, err := tx.Exec(ctx, `update player_tag set active=false where game_id=1 and tag=$1 and active`,
		tag)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into player_tag (game_id, tag, player_id, country, author_id, set_by, active, source)
		values (1,$1,$2,$3,$4,$5,true,$6)`, tag, player, country, player, setBy, source)
	return err
}

// TagByAuthor returns the active tag bound to the author, if any. Used to
// carry the tag into stored posts and the model context.
func (r *Repo) TagByAuthor(ctx context.Context, tx pgx.Tx, author int64) (string, error) {
	var tag string
	err := tx.QueryRow(ctx, `select tag from player_tag where game_id=1 and player_id=$1 and active
		order by set_at desc limit 1`, author).Scan(&tag)
	if err != nil {
		return "", err
	}
	return tag, nil
}

// DistinctAuthors lists authors seen in public posts with their latest known
// Telegram tag, so the host can bind them even before a player wrote in DM.
func (r *Repo) DistinctAuthors(ctx context.Context, tx pgx.Tx) ([]AuthorRow, error) {
	rows, err := tx.Query(ctx, `select coalesce(author_id,0), coalesce(max(sender_tag) filter (where coalesce(sender_tag,'') <> ''), ''), count(*), max(posted_at)
		from pub_revision where game_id=1 and not voided and author_id is not null
		group by author_id order by max(posted_at) desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuthorRow{}
	for rows.Next() {
		var a AuthorRow
		if err := rows.Scan(&a.AuthorID, &a.Tag, &a.Posts, &a.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

type AuthorRow struct {
	AuthorID int64
	Tag      string
	Posts    int64
	LastSeen time.Time
}

// CountriesFull returns every country row for the web players view.
func (r *Repo) CountriesFull(ctx context.Context, tx pgx.Tx) ([]CountryRow, error) {
	rows, err := tx.Query(ctx, `select code, title, coalesce(player_id,0), npc_order, active, npc_enabled
		from country where game_id=1 order by code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CountryRow{}
	for rows.Next() {
		var c CountryRow
		if err := rows.Scan(&c.Code, &c.Title, &c.PlayerID, &c.NPCOrder, &c.Active, &c.NPCEnabled); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type CountryRow struct {
	Code       string
	Title      string
	PlayerID   int64
	NPCOrder   *int16
	Active     bool
	NPCEnabled bool
}

// StoreImportRaw persists a prepared import batch as raw JSON.
func (r *Repo) StoreImportRaw(ctx context.Context, tx pgx.Tx, id string, createdBy int64, items any, total int) error {
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into web_import_batch (id, game_id, created_by, items, total, status)
		values ($1,1,$2,$3,$4,'prepared')`, id, createdBy, raw, total)
	return err
}

// StoreImportBatch persists a prepared import before confirmation.
func (r *Repo) StoreImportBatch(ctx context.Context, tx pgx.Tx, id string, createdBy int64, items any, total int) error {
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into web_import_batch (id, game_id, created_by, items, total, status)
		values ($1,1,$2,$3,$4,'prepared')`, id, createdBy, raw, total)
	return err
}

// AdvanceImportBatch marks one processed portion; it is idempotent on status.
func (r *Repo) AdvanceImportBatch(ctx context.Context, tx pgx.Tx, id string, done int, status string) error {
	_, err := tx.Exec(ctx, `update web_import_batch set done=$2, status=$3 where id=$1 and status in ('prepared','running','paused')`,
		id, done, status)
	return err
}

func (r *Repo) SetImportBatchStatus(ctx context.Context, tx pgx.Tx, id, status, errMsg string) error {
	_, err := tx.Exec(ctx, `update web_import_batch set status=$2, error=nullif($3,'') where id=$1`, id, status, errMsg)
	return err
}

// ImportState reports the current batch and its progress; a finished or
// failed batch stays visible until the next one replaces it.
func (r *Repo) LatestImportBatch(ctx context.Context, tx pgx.Tx) (string, []byte, int, int, string, string, error) {
	var id, status, errMsg string
	var items []byte
	var total, done int
	err := tx.QueryRow(ctx, `select id, items, total, done, status, coalesce(error,'') from web_import_batch
		where game_id=1 order by (status in ('prepared','running','paused')) desc, created_at desc limit 1`).
		Scan(&id, &items, &total, &done, &status, &errMsg)
	return id, items, total, done, status, errMsg, err
}

// PendingImportBatch returns the latest non-finished batch, if any.
func (r *Repo) PendingImportBatch(ctx context.Context, tx pgx.Tx) (string, []byte, int, int, string, error) {
	var id, status string
	var items []byte
	var total, done int
	err := tx.QueryRow(ctx, `select id, items, total, done, status from web_import_batch
		where game_id=1 and status in ('prepared','running','paused') order by created_at desc limit 1`).
		Scan(&id, &items, &total, &done, &status)
	if err != nil {
		return "", nil, 0, 0, "", err
	}
	return id, items, total, done, status, nil
}

// WebEvents is the read model for the overview screen: real stored revisions,
// no model calls. Filters compose; visibility restricts to one country view.
// Every row carries the action contract: the optimistic version (the game
// generation), the processing flag of the current extract job and the stored
// extraction error.
func (r *Repo) WebEvents(ctx context.Context, tx pgx.Tx, countries []string, query string, from, to time.Time, msgID int64, limit int) ([]WebEventRow, error) {
	// A post matches when its author country or any affected-country binding
	// is in the filter set; an empty set shows everything.
	rows, err := tx.Query(ctx, `select p.msg_id, p.rev, p.game_day::text, p.posted_at, coalesce(p.country,''), p.origin, p.body,
			coalesce(p.author_id,0), coalesce(p.sender_tag,''),
			coalesce((select string_agg(pc.code, ',' order by pc.code) from post_country pc
				where pc.game_id=p.game_id and pc.msg_id=p.msg_id and pc.rev=p.rev), ''),
			-- A failed extraction is retryable only on the latest revision at the
			-- current generation; older revisions are rebuilt, not retried.
			p.rev=(select max(rev) from pub_revision r2 where r2.game_id=p.game_id and r2.msg_id=p.msg_id and not r2.voided)
				and exists (select 1 from job j where j.kind='extract'
					and j.dedup='E'||p.msg_id::text||'.'||p.rev::text
					and j.generation=(select generation from game where id=1) and j.status='failed'),
			-- Action contract: the optimistic version, the in-flight flag and
			-- the stored error of the current extract job of this revision.
			(select generation from game where id=1),
			exists (select 1 from job j where j.kind='extract'
				and j.dedup='E'||p.msg_id::text||'.'||p.rev::text
				and j.generation=(select generation from game where id=1)
				and j.status in ('pending','active')),
			coalesce((select j.error_code from job j where j.kind='extract'
				and j.dedup='E'||p.msg_id::text||'.'||p.rev::text
				and j.generation=(select generation from game where id=1) and j.status='failed'
				order by j.updated_at desc limit 1),''),
			-- The parse result travels with the row under the same binding as
			-- the knowledge page: the latest non-voided revision at the
			-- current generation only, so a superseded row never shows up.
			coalesce((select e.effects from effect_set e where e.game_id=p.game_id
				and e.msg_id=p.msg_id and e.rev=p.rev
				and e.generation=(select generation from game where id=1)
				order by e.generation desc limit 1),'[]'::jsonb),
			coalesce((select e.unresolved from effect_set e where e.game_id=p.game_id
				and e.msg_id=p.msg_id and e.rev=p.rev
				and e.generation=(select generation from game where id=1)
				order by e.generation desc limit 1),'[]'::jsonb)
		from pub_revision p
		-- Only the newest revision of each message is listed: a voided newest
		-- revision (an archived war post) hides all older revisions too.
		where p.game_id=1 and not p.voided
			and p.rev=(select max(rev) from pub_revision r3 where r3.game_id=p.game_id and r3.msg_id=p.msg_id)
			and ($1::text[] is null or coalesce(p.country,'')=any($1::text[])
				or exists (select 1 from post_country pc where pc.game_id=p.game_id
					and pc.msg_id=p.msg_id and pc.rev=p.rev and pc.code=any($1::text[])))
			and ($2='' or p.body ilike '%'||$2||'%' or to_tsvector('russian',p.body) @@ plainto_tsquery('russian',$2))
			and ($3::date is null or p.game_day>=$3::date)
			and ($4::date is null or p.game_day<=$4::date)
			and ($5::bigint is null or p.msg_id=$5)
		order by p.posted_at desc limit $6`,
		nullableTextArray(countries), query, nullableDay(from), nullableDay(to), nullableID(msgID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebEventRow{}
	for rows.Next() {
		var e WebEventRow
		if err := rows.Scan(&e.MsgID, &e.Rev, &e.Day, &e.PostedAt, &e.Country, &e.Origin, &e.Body, &e.AuthorID, &e.SenderTag, &e.Affected, &e.ExtractFailed, &e.Version, &e.Processing, &e.ExtractError, &e.Effects, &e.Unresolved); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullableID(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullableTextArray(v []string) any {
	if len(v) == 0 {
		return nil
	}
	return v
}

type WebEventRow struct {
	MsgID     int64
	Rev       int
	Day       string
	PostedAt  time.Time
	Country   string
	Origin    string
	Body      string
	AuthorID  int64
	SenderTag string
	Affected  string
	// ExtractFailed marks the latest revision whose extraction failed at the
	// current generation and can be requeued by the host.
	ExtractFailed bool
	// Version is the optimistic action token: the game generation at read
	// time. Processing marks an extract job in flight at that generation,
	// ExtractError the stored provider error of a failed one.
	Version      int64
	Processing   bool
	ExtractError string
	// The parse result of the latest revision at the current generation,
	// bound exactly like the knowledge page. Effects are the accepted
	// extractions, Unresolved the quotes the model refused to decide.
	Effects    []byte
	Unresolved []byte
}

func nullableDay(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Format("2006-01-02")
}

// TagHint returns the current tag hint for one author: the actual display
// tag from getChatMember (ChatMemberMember.tag or
// ChatMemberAdministrator.custom_title), stored separately from history.
func (r *Repo) TagHint(ctx context.Context, tx pgx.Tx, author int64) (string, error) {
	var tag string
	err := tx.QueryRow(ctx, `select tag from player_tag where game_id=1 and player_id=$1 and source='getchatmember' and active
		order by set_at desc limit 1`, author).Scan(&tag)
	if err != nil {
		return "", err
	}
	return tag, nil
}

// SetTagHint stores the actual current tag fetched from getChatMember.
// It is a display hint only: it never overrides a stored historical
// sender_tag and never grants permissions.
func (r *Repo) SetTagHint(ctx context.Context, tx pgx.Tx, author int64, tag string) error {
	_, err := tx.Exec(ctx, `update player_tag set active=false where game_id=1 and player_id=$1 and source='getchatmember'`, author)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into player_tag (game_id, tag, player_id, country, author_id, set_by, active, source)
		values (1,$1,$2,'',0,0,true,'getchatmember')`, tag, author)
	return err
}

// AuthorsWithoutTag returns known authors whose latest historical posts have
// no sender_tag at all, so the UI can offer to fetch current hints.
func (r *Repo) AuthorsWithoutTag(ctx context.Context, tx pgx.Tx) ([]int64, error) {
	rows, err := tx.Query(ctx, `with latest as (
		select distinct on (author_id) author_id, sender_tag
		from pub_revision where game_id=1 and not voided order by author_id, posted_at desc
	) select author_id from latest where sender_tag=''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CurrentHead returns the latest snapshot seq. It is the read anchor of the
// web knowledge view.
func (r *Repo) CurrentHead(ctx context.Context, tx pgx.Tx) (int64, error) {
	var head int64
	err := tx.QueryRow(ctx, `select head from game where id=1`).Scan(&head)
	return head, err
}

func (r *Repo) GameDay(ctx context.Context, tx pgx.Tx) (string, error) {
	var day string
	err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day)
	return day, err
}

// NextWebEventID returns the next synthetic id for manually added events.
// Telegram message ids are positive, so manual entries decrease below zero
// and can never collide.
func (r *Repo) NextWebEventID(ctx context.Context, tx pgx.Tx) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `select coalesce(min(msg_id),0)-1 from pub_revision where game_id=1`).Scan(&id)
	if id > -1 {
		id = -1
	}
	return id, err
}

// AuthorSampleTexts returns the newest bodies of one author for tag
// suggestions. Public material only.
func (r *Repo) AuthorSampleTexts(ctx context.Context, tx pgx.Tx, author int64, limit int) ([]string, error) {
	rows, err := tx.Query(ctx, `select body from pub_revision where game_id=1 and author_id=$1 and not voided
		order by posted_at desc limit $2`, author, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, rows.Err()
}
