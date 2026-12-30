package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// LatestScenario returns the newest imported scenario JSON.
func (r *Repo) LatestScenario(ctx context.Context) ([]byte, error) {
	var raw []byte
	err := r.pool.QueryRow(ctx, `select data from scenario order by imported_at desc limit 1`).Scan(&raw)
	return raw, err
}

// CreateInitialGame inserts the single game row. It reports whether the row
// was created; an existing installation is not modified.
func (r *Repo) CreateInitialGame(ctx context.Context, tx pgx.Tx, admin int64, tz, day, version string) (bool, error) {
	tag, err := tx.Exec(ctx, `insert into game(id,tg_chat,events_thread,admin_user,tz,game_day,config)
		values(1,0,0,$1,$2,$3,$4) on conflict(id) do nothing`, admin, tz, day, map[string]string{"version": version})
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func (r *Repo) InstallationMatches(ctx context.Context, tx pgx.Tx, admin int64, version string) (bool, error) {
	var match bool
	err := tx.QueryRow(ctx, `select admin_user=$1 and config->>'version'=$2 from game where id=1`, admin, version).Scan(&match)
	return match, err
}

func (r *Repo) InsertScenario(ctx context.Context, tx pgx.Tx, version string, data []byte) error {
	_, err := tx.Exec(ctx, `insert into scenario(version,data) values($1,$2)`, version, data)
	return err
}

type CountrySeed struct {
	Code, Title, Profile string
	Player               int64
	NPCOrder             *int
	NPCEnabled           bool
}

func (r *Repo) InsertCountrySeed(ctx context.Context, tx pgx.Tx, c CountrySeed) error {
	_, err := tx.Exec(ctx, `insert into country(game_id,code,title,player_id,npc_order,active,npc_enabled,profile)
		values(1,$1,$2,nullif($3::bigint,0),$4,true,$5,$6)`,
		c.Code, c.Title, c.Player, c.NPCOrder, c.NPCEnabled, map[string]string{"text": c.Profile})
	return err
}

type PlaceSeed struct {
	ID, Source, From, Until string
	Names                   []string
	Data                    []byte
}

func (r *Repo) InsertGeo(ctx context.Context, tx pgx.Tx, version string, p PlaceSeed) error {
	_, err := tx.Exec(ctx, `insert into geo values($1,$2,$3,$4,$5,$6,$7)`, version, p.ID, p.Names, p.From, p.Until, p.Source, p.Data)
	return err
}

func (r *Repo) InsertInitialProjection(ctx context.Context, tx pgx.Tx, state []byte) error {
	_, err := tx.Exec(ctx, `insert into projection values(1,0,$1)`, state)
	return err
}

// RevisionState is the newest stored revision of one public message. The
// origin, author, country and historical tag ride along so a web correction
// can create the next revision without losing attribution.
type RevisionState struct {
	Rev       int64
	Body, Day string
	Sent      time.Time
	Edited    *time.Time
	UpdateID  int64
	Voided    bool
	Dated     bool
	AuthorID  int64
	Origin    string
	Country   string
	SenderTag string
}

func (r *Repo) LastRevisionState(ctx context.Context, tx pgx.Tx, msg int64) (RevisionState, error) {
	var s RevisionState
	err := tx.QueryRow(ctx, `select rev,body,posted_at,edited_at,game_day::text,update_id,voided,dated,
			coalesce(author_id,0),origin,coalesce(country,''),coalesce(sender_tag,'')
		from pub_revision where game_id=1 and msg_id=$1 order by rev desc limit 1`, msg).
		Scan(&s.Rev, &s.Body, &s.Sent, &s.Edited, &s.Day, &s.UpdateID, &s.Voided, &s.Dated,
			&s.AuthorID, &s.Origin, &s.Country, &s.SenderTag)
	return s, err
}

// ClaimEventDate applies one probe verdict under the durable watermark
// (chat, msg, update). It returns false when the attempt is outdated: a
// newer update of the same message has already been applied, so a late
// answer — including one from a previously rejected edit — must not win.
// An empty day records a rejected attempt and never moves the calendar.
func (r *Repo) ClaimEventDate(ctx context.Context, tx pgx.Tx, chat, msg, update int64, day string) (bool, error) {
	tag, err := tx.Exec(ctx, `insert into event_watermark(chat_id,msg_id,update_id,day)
		values($1,$2,$3,nullif($4,'')::date)
		on conflict (chat_id,msg_id) do update set update_id=excluded.update_id, day=excluded.day
		where excluded.update_id > event_watermark.update_id`, chat, msg, update, day)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *Repo) AdvanceHeadDay(ctx context.Context, tx pgx.Tx) (head, generation int64, today string, err error) {
	err = tx.QueryRow(ctx, `update game set head=head+1 where id=1 returning head,generation,game_day::text`).Scan(&head, &generation, &today)
	return
}

func (r *Repo) HasLaterPost(ctx context.Context, tx pgx.Tx, day string, sent time.Time, msg int64) (bool, error) {
	var later bool
	err := tx.QueryRow(ctx, `select exists(select 1 from pub_revision where game_id=1 and (game_day,posted_at,msg_id)>($1,$2,$3))`, day, sent, msg).Scan(&later)
	return later, err
}

func (r *Repo) InsertRevision(ctx context.Context, tx pgx.Tx, msg, rev, seq int64, sent time.Time, edited *time.Time, day string, author int64, origin, body string, voided bool, country string, updateID int64) error {
	return r.InsertRevisionTagged(ctx, tx, msg, rev, seq, sent, edited, day, author, origin, body, voided, country, updateID, "", false)
}

// InsertRevisionTagged also stores the historical sender tag as it was known
// at the moment of the event; legacy callers keep the plain signature.
// dated marks a revision whose ISO day was recognised from the post itself.
func (r *Repo) InsertRevisionTagged(ctx context.Context, tx pgx.Tx, msg, rev, seq int64, sent time.Time, edited *time.Time, day string, author int64, origin, body string, voided bool, country string, updateID int64, tag string, dated bool) error {
	_, err := tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,edited_at,game_day,author_id,origin,body,voided,country,update_id,sender_tag,dated)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,nullif($11,''),$12,$13,$14)`,
		msg, rev, seq, sent, edited, day, author, origin, body, voided, country, updateID, tag, dated)
	return err
}

// RecomputeGameDay derives the calendar from the posts: the latest revision
// per message is picked first (distinct on), and both the dated and the voided
// filters apply to that pick, so a voided post never resurrects an older
// dated revision of the same message. When no dated active revision exists
// yet the previous — manual — calendar is kept, so an empty end of history is
// safe and the first dated post replaces the manual date once and only once.
func (r *Repo) RecomputeGameDay(ctx context.Context, tx pgx.Tx) (string, error) {
	var day string
	err := tx.QueryRow(ctx, `update game set game_day=coalesce((
			select max(game_day) from (
				select distinct on(msg_id) msg_id, game_day, dated, voided from pub_revision
				where game_id=1
				order by msg_id, rev desc) d
			where dated and not voided), game_day)
		where id=1 returning game_day::text`).Scan(&day)
	return day, err
}

func (r *Repo) ActivePostCount(ctx context.Context, tx pgx.Tx) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, `select count(distinct msg_id) from pub_revision where game_id=1 and msg_id not in (select msg_id from pub_revision where voided)`).Scan(&n)
	return n, err
}

func (r *Repo) BumpGeneration(ctx context.Context, tx pgx.Tx) (int64, error) {
	var gen int64
	err := tx.QueryRow(ctx, `update game set generation=generation+1 where id=1 returning generation`).Scan(&gen)
	return gen, err
}

func (r *Repo) SupersedeExtractJobs(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `update job set status='superseded' where kind='extract' and status in ('pending','active')`)
	return err
}

func (r *Repo) InsertProjection(ctx context.Context, tx pgx.Tx, generation int64, state []byte) error {
	_, err := tx.Exec(ctx, `insert into projection values($1,0,$2)`, generation, state)
	return err
}

type PostRef struct {
	Msg, Rev int64
	Day      string
}

func (r *Repo) ActivePostsInOrder(ctx context.Context, tx pgx.Tx) ([]PostRef, error) {
	rows, err := tx.Query(ctx, `select msg_id,rev,game_day::text from (
		select distinct on(msg_id) msg_id,rev,body,game_day,posted_at,country,voided,origin
		from pub_revision where game_id=1 order by msg_id,rev desc) p
		where not voided order by game_day,posted_at,msg_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PostRef, error) {
		var p PostRef
		err := row.Scan(&p.Msg, &p.Rev, &p.Day)
		return p, err
	})
}

// SourceText returns the stored body, country, author id and the historical
// sender tag of one revision.
func (r *Repo) SourceText(ctx context.Context, tx pgx.Tx, msg, rev int64) (body, country string, author int64, tag string, err error) {
	err = tx.QueryRow(ctx, `select body,coalesce(country,''),coalesce(author_id,0),coalesce(sender_tag,'') from pub_revision where game_id=1 and msg_id=$1 and rev=$2 and not voided`, msg, rev).
		Scan(&body, &country, &author, &tag)
	return
}

func (r *Repo) ProjectionState(ctx context.Context, tx pgx.Tx, generation, position int64) ([]byte, error) {
	var state []byte
	err := tx.QueryRow(ctx, `select state from projection where generation=$1 and position=$2`, generation, position).Scan(&state)
	return state, err
}

func (r *Repo) LastCorrection(ctx context.Context, tx pgx.Tx, msg, rev int64) ([]byte, error) {
	var data []byte
	err := tx.QueryRow(ctx, `select data from correction where msg_id=$1 and rev=$2 order by generation desc limit 1`, msg, rev).Scan(&data)
	return data, err
}

type EffectSet struct {
	InputHash  string
	Bundle     string
	Effects    []byte
	Unresolved []byte
}

func (r *Repo) InsertEffectSet(ctx context.Context, tx pgx.Tx, msg, rev, generation int64, e EffectSet) error {
	_, err := tx.Exec(ctx, `insert into effect_set(game_id,msg_id,rev,generation,input_hash,bundle,effects,unresolved)
		values(1,$1,$2,$3,$4,$5,$6,$7)`, msg, rev, generation, e.InputHash, e.Bundle, e.Effects, e.Unresolved)
	return err
}

func (r *Repo) SaveProjection(ctx context.Context, tx pgx.Tx, state []byte, position, generation int64) error {
	_, err := tx.Exec(ctx, `update projection set state=$1,position=$2 where generation=$3`, state, position, generation)
	return err
}

// ReadyDay advances readiness and returns the calendar day; it refuses to move
// ready past head.
func (r *Repo) ReadyDay(ctx context.Context, tx pgx.Tx, head int64, blocked bool) (string, error) {
	var day string
	err := tx.QueryRow(ctx, `update game set ready=$1,blocked=$2 where id=1 and head>=$1 and ready<=$1 returning game_day::text`, head, blocked).Scan(&day)
	return day, err
}

func (r *Repo) InsertSnapshot(ctx context.Context, tx pgx.Tx, head int64, world, plans, sources []byte) error {
	_, err := tx.Exec(ctx, `insert into snapshot(game_id,seq,game_day,facts,plans,source_map)
		select 1,$1,game_day,$2,$3,$4 from game where id=1`, head, world, plans, sources)
	return err
}
