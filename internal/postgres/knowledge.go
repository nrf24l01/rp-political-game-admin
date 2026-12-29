package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// SourceRow is a public event revision as stored, before domain conversion.
type SourceRow struct {
	ID, Body, Day, Country, SenderTag string
	Author                            pgtype.Int8
}

const visiblePosts = `with posts as (
	select m.key as id,m.value::bigint as generation,p.msg_id,p.rev,p.body,p.game_day,p.posted_at,
		coalesce(p.country,'') as country,p.origin,p.sender_tag,p.author_id
	from snapshot s cross join lateral jsonb_each_text(s.source_map) m
	join pub_revision p on m.key='E'||p.msg_id||'.'||p.rev
	where s.game_id=1 and s.seq=$1 and p.game_id=s.game_id and p.seq<=s.seq
		and p.game_day<=$2 and not p.voided
) `

const newest = ` order by game_day desc,posted_at desc,msg_id desc `
const publicFields = `select id,body,game_day::text,coalesce(country,''),coalesce(sender_tag,''),coalesce(author_id,0) from posts `
const textMatch = `(to_tsvector('russian',body) @@ plainto_tsquery('russian',$3)
	or strpos(lower(body),lower($3))>0)`

const contextPosts = `, picks as (
	select id,0 priority from posts where id=any($4)
	union all (select id,1 from posts where id=any($5) or body ~* any($6::text[])` + newest + `limit 6)
	union all (select id,2 from posts where $3<>'' and ` + textMatch + newest + `limit 10)
	union all (select id,3 from posts where $7<>'' and country=$7 and origin='npc'` + newest + `limit 8)
	union all (select id,4 from posts` + newest + `limit 12)
) ` + publicFields + `join (select id,min(priority) priority from picks group by id) picked using(id)
	order by priority,game_day desc,posted_at desc,msg_id desc`

func collectSources(rows pgx.Rows) ([]SourceRow, error) {
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (SourceRow, error) {
		var s SourceRow
		err := row.Scan(&s.ID, &s.Body, &s.Day, &s.Country, &s.SenderTag, &s.Author)
		return s, err
	})
}

func (r *Repo) SnapshotFacts(ctx context.Context, tx pgx.Tx, seq int64) ([]byte, error) {
	var facts []byte
	err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 and seq=$1`, seq).Scan(&facts)
	return facts, err
}

// IsWarPost reports whether the message is accepted into the war chronicle.
func (r *Repo) IsWarPost(ctx context.Context, tx pgx.Tx, msg int64) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `select exists(select 1 from war_post where msg_id=$1)`, msg).Scan(&ok)
	return ok, err
}

// VisibleRefs keeps only source IDs visible in the pinned snapshot.
func (r *Repo) VisibleRefs(ctx context.Context, tx pgx.Tx, snapshot int64, day string, refs []string) ([]string, error) {
	rows, err := tx.Query(ctx, visiblePosts+`select id from posts where id=any($3)`, snapshot, day, refs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}

func (r *Repo) ContextSources(ctx context.Context, tx pgx.Tx, snapshot int64, day, query string, required, related, patterns []string, country string) ([]SourceRow, error) {
	rows, err := tx.Query(ctx, visiblePosts+contextPosts, snapshot, day, query, required, related, patterns, country)
	if err != nil {
		return nil, err
	}
	return collectSources(rows)
}

// ContextBattleSources is the battle variant of ContextSources: only the
// required refs and the party-related picks. No unconditional newest-post
// bucket and no country bucket: the whole-world tail never enters a battle
// digest, and the conflict history travels through the round inputs.
const battleContextPosts = `, picks as (
	select id,0 priority from posts where id=any($3)
	union all (select id,1 from posts where id=any($4) or body ~* any($5::text[])` + newest + `limit 40)
) ` + publicFields + `join (select id,min(priority) priority from picks group by id) picked using(id)
	order by priority,game_day desc,posted_at desc,msg_id desc`

func (r *Repo) ContextBattleSources(ctx context.Context, tx pgx.Tx, snapshot int64, day string, required, related, patterns []string) ([]SourceRow, error) {
	rows, err := tx.Query(ctx, visiblePosts+battleContextPosts, snapshot, day, required, related, patterns)
	if err != nil {
		return nil, err
	}
	return collectSources(rows)
}

func (r *Repo) SearchSources(ctx context.Context, tx pgx.Tx, snapshot int64, day, query string, patterns, entityPatterns []string, offset uint32) ([]SourceRow, error) {
	rows, err := tx.Query(ctx, visiblePosts+publicFields+`
		where (`+textMatch+` or (country||' '||body) ~* any($4::text[]))
		and (country||' '||body) ~* all($5::text[])`+newest+`limit 11 offset $6`,
		snapshot, day, query, patterns, entityPatterns, offset)
	if err != nil {
		return nil, err
	}
	return collectSources(rows)
}

func (r *Repo) SourcesByID(ctx context.Context, tx pgx.Tx, snapshot int64, day string, ids []string) ([]SourceRow, error) {
	rows, err := tx.Query(ctx, visiblePosts+publicFields+`where id=any($3) order by array_position($3::text[],id)`, snapshot, day, ids)
	if err != nil {
		return nil, err
	}
	return collectSources(rows)
}

const battleOutcomes = `where (country||' '||body) ~* all($3::text[]) and (
	body ~* '\m(итог[иа]? (боя|битвы|сражения)|после боя|потерял[аио]?|удержал[аио]?|захвачен[аыо]?|взят[аыо]?|занят[аыо]?|отступил[аио]?)\M'
	or body ~* '\m(бой|битва|сражение)\M.{0,80}\m(заверш[её]н|закончил|окончен|побед|поражени)'
	or exists (select 1 from effect_set e cross join lateral jsonb_array_elements(e.effects) x
		where e.game_id=1 and e.msg_id=posts.msg_id and e.rev=posts.rev and e.generation=posts.generation
		and (x->>'key' in ('control','defense','state')
			or x->>'key' in ('personnel','operational_aircraft') and x->>'op' in ('add','report')))
	-- The approved settlement of a closed conflict: one synthetic web event
	-- linked to its topic through war_post with a negative (synthetic) id.
	or (posts.msg_id<0 and exists (select 1 from war_post wp where wp.msg_id=posts.msg_id)))`

func (r *Repo) BattleOutcomeSources(ctx context.Context, tx pgx.Tx, snapshot int64, day string, patterns []string, limit int) ([]SourceRow, error) {
	rows, err := tx.Query(ctx, visiblePosts+publicFields+battleOutcomes+newest+`limit $4`, snapshot, day, patterns, limit)
	if err != nil {
		return nil, err
	}
	return collectSources(rows)
}

func (r *Repo) EvidencePut(ctx context.Context, tx pgx.Tx, jobID, attempt string, ids []string) error {
	_, err := tx.Exec(ctx, `insert into public_evidence(job_id,attempt_id,source_id)
		select $1,$2,id from unnest($3::text[]) id where id<>'' on conflict do nothing`, jobID, attempt, ids)
	return err
}

func (r *Repo) EvidenceList(ctx context.Context, tx pgx.Tx, jobID, attempt string) ([]string, error) {
	rows, err := tx.Query(ctx, `select source_id from public_evidence where job_id=$1 and attempt_id=$2`, jobID, attempt)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}

type Restriction struct {
	ID, Body, Parties string
	Rev               int64
}

func (r *Repo) RestrictionsFor(ctx context.Context, tx pgx.Tx, day, country string) ([]Restriction, error) {
	rows, err := tx.Query(ctx, `select id::text,rev,body,coalesce(array_to_string(parties,','),'') from restricted_note
		where game_id=1 and not disabled and start_day<=$1::date and (end_day is null or end_day>=$1::date)
		and ($2 = any(country_scopes)) order by start_day,id,rev`, day, country)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Restriction, error) {
		var x Restriction
		err := row.Scan(&x.ID, &x.Rev, &x.Body, &x.Parties)
		return x, err
	})
}
