package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// EffectRow is one extract result as stored: the public revision it belongs
// to plus the effects and unresolved quotes of the current generation.
type EffectRow struct {
	Msg        int64
	Rev        int
	Generation int64
	Day        string
	Country    string
	Origin     string
	Body       string
	Effects    []byte
	Unresolved []byte
}

// knowledgeBase binds every knowledge list query to the live extract state,
// exactly like ActivePostsInOrder binds the chronicle: only the latest
// revision of a message (which must not be voided — voided posts drop out
// together with their extracts, web posts keep their negative msg_id) and
// only the effect_set generation of the current game, so a superseded
// generation never shows up as if it were current.
const knowledgeBase = `from effect_set e
	join pub_revision p on p.game_id=1 and p.msg_id=e.msg_id and p.rev=e.rev
	where e.game_id=1 and not p.voided
		and e.rev=(select l.rev from pub_revision l where l.game_id=1 and l.msg_id=e.msg_id order by l.rev desc limit 1)
		and e.generation=(select generation from game where id=1)`

// KnowledgeEffects lists extract results with filters: country, effect key,
// day range, source text or effect value/subject, unresolved-only. History
// stays reachable by generation: every correction inserts a new row, old
// ones are never touched — but only the current generation is listed.
func (r *Repo) KnowledgeEffects(ctx context.Context, tx pgx.Tx, country, key, from, to, query string, unresolved bool, limit, offset int) ([]EffectRow, error) {
	rows, err := tx.Query(ctx, `select e.msg_id,e.rev,e.generation,p.game_day::text,coalesce(p.country,''),p.origin,p.body,
			coalesce(nullif(e.effects,'null'::jsonb),'[]'::jsonb),coalesce(nullif(e.unresolved,'null'::jsonb),'[]'::jsonb)
		`+knowledgeBase+`
		and ($1='' or coalesce(p.country,'')=$1
			or exists (select 1 from post_country pc where pc.game_id=1 and pc.msg_id=e.msg_id and pc.rev=e.rev and pc.code=$1))
		and ($2='' or exists (select 1 from jsonb_array_elements(coalesce(nullif(e.effects,'null'::jsonb),'[]'::jsonb)) x where x->>'key'=$2))
		and p.game_day>=coalesce(nullif($3,'')::date,'-infinity')
		and p.game_day<=coalesce(nullif($4,'')::date,'infinity')
		and ($5='' or to_tsvector('russian',p.body) @@ plainto_tsquery('russian',$5)
			or strpos(lower(p.body),lower($5))>0
			or exists (select 1 from jsonb_array_elements(coalesce(nullif(e.effects,'null'::jsonb),'[]'::jsonb)) x
				where strpos(lower(coalesce(x->>'value','')),lower($5))>0
					or strpos(lower(coalesce(x->>'subject','')),lower($5))>0))
		and (not $6 or jsonb_array_length(coalesce(nullif(e.unresolved,'null'::jsonb),'[]'::jsonb))>0)
		order by p.game_day desc,e.msg_id desc,p.rev desc limit $7 offset $8`,
		country, key, from, to, query, unresolved, limit, offset)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (EffectRow, error) {
		var x EffectRow
		err := row.Scan(&x.Msg, &x.Rev, &x.Generation, &x.Day, &x.Country, &x.Origin, &x.Body, &x.Effects, &x.Unresolved)
		return x, err
	})
}

// LatestEffects returns the stored effects and unresolved quotes of the
// CURRENT game generation of the LATEST revision the caller names. The
// knowledgeBase bind keeps it on the same footing as the list: the latest
// non-voided revision, the current game generation, no superseded rows.
// unresolved coalesces to an empty array so NULL never breaks the scan.
func (r *Repo) LatestEffects(ctx context.Context, tx pgx.Tx, msg, rev int64) (effects, unresolved []byte, generation int64, day string, err error) {
	err = tx.QueryRow(ctx, `select coalesce(nullif(e.effects,'null'::jsonb),'[]'::jsonb),
			coalesce(nullif(e.unresolved,'null'::jsonb),'[]'::jsonb),e.generation,p.game_day::text
		`+knowledgeBase+` and e.msg_id=$1 and e.rev=$2`, msg, rev).
		Scan(&effects, &unresolved, &generation, &day)
	return effects, unresolved, generation, day, err
}

// UnextractedPosts lists the active posts (latest non-voided revision) whose
// CURRENT-generation extract left them completely unsolved: no effects at all
// and at least one unresolved quote, without any manual correction. Media
// placeholders can never extract and stay out. The country matches the author
// binding or any post_country row, exactly like the KnowledgeEffects list.
func (r *Repo) UnextractedPosts(ctx context.Context, tx pgx.Tx, country string) ([]PostRef, error) {
	rows, err := tx.Query(ctx, `select distinct on (p.msg_id) p.msg_id,p.rev,'' from (
		select distinct on (msg_id) msg_id,rev,body,country,voided
		from pub_revision where game_id=1 order by msg_id,rev desc) p
		join effect_set e on e.game_id=1 and e.msg_id=p.msg_id and e.rev=p.rev
			and e.generation=(select generation from game where id=1)
		where not p.voided
			and jsonb_array_length(coalesce(nullif(e.effects,'null'::jsonb),'[]'::jsonb))=0
			and jsonb_array_length(coalesce(nullif(e.unresolved,'null'::jsonb),'[]'::jsonb))>0
			and p.body not like '[media]%'
			and not exists (select 1 from correction c where c.msg_id=p.msg_id and c.rev=p.rev)
			and ($1='' or coalesce(p.country,'')=$1
				or exists (select 1 from post_country pc where pc.game_id=1 and pc.msg_id=p.msg_id and pc.rev=p.rev and pc.code=$1))
		order by p.msg_id`, country)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PostRef, error) {
		var p PostRef
		err := row.Scan(&p.Msg, &p.Rev, &p.Day)
		return p, err
	})
}

// LatestEffectSetAny returns the stored extraction of one revision from the
// newest generation that has one, regardless of the current game generation:
// the replay of a rebuild must read the result the projection actually used,
// even after the generation counter moved.
func (r *Repo) LatestEffectSetAny(ctx context.Context, tx pgx.Tx, msg, rev int64) (effects, unresolved []byte, err error) {
	err = tx.QueryRow(ctx, `select coalesce(nullif(e.effects,'null'::jsonb),'[]'::jsonb),
			coalesce(nullif(e.unresolved,'null'::jsonb),'[]'::jsonb)
		from effect_set e where e.game_id=1 and e.msg_id=$1 and e.rev=$2
		order by e.generation desc limit 1`, msg, rev).Scan(&effects, &unresolved)
	return
}

// GameGeneration returns the current generation of game 1: the optimistic
// version token for web corrections. Read-only; the correction path locks
// the game row through InTx before calling this.
func (r *Repo) GameGeneration(ctx context.Context, tx pgx.Tx) (int64, error) {
	var gen int64
	err := tx.QueryRow(ctx, `select generation from game where id=1`).Scan(&gen)
	return gen, err
}
