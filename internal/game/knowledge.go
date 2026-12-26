package game

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// source_map pins both the exact public revision and its extraction generation.
// Only fields from this projection are available to event retrieval.
const visiblePosts = `with posts as (
	select m.key as id,m.value::bigint as generation,p.msg_id,p.rev,p.body,p.game_day,p.posted_at,
		coalesce(p.country,'') as country,p.origin
	from snapshot s cross join lateral jsonb_each_text(s.source_map) m
	join pub_revision p on m.key='E'||p.msg_id||'.'||p.rev
	where s.game_id=1 and s.seq=$1 and p.game_id=s.game_id and p.seq<=s.seq
		and p.game_day<=$2 and not p.voided
) `

const newest = ` order by game_day desc,posted_at desc,msg_id desc `
const publicFields = `select id,body,game_day::text,country from posts `

func publicSources(ctx context.Context, tx pgx.Tx, r *Run, sql string, args ...any) ([]domain.Source, error) {
	args = append([]any{r.Job.Expected.Snapshot, r.Meta.Day}, args...)
	rows, err := tx.Query(ctx, visiblePosts+sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[domain.Source])
}

func snapshotWorld(ctx context.Context, tx pgx.Tx, r *Run) (domain.World, error) {
	var w domain.World
	err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 and seq=$1`, r.Job.Expected.Snapshot).Scan(&w)
	if err != nil {
		return w, err
	}
	// A backdated effect can predate the post that disclosed it. Do not expose
	// that post through a fact's quote or grant its ID to a historical question.
	var refs []string
	for _, f := range w.Facts {
		if strings.HasPrefix(f.Ref, "E") && f.Since <= r.Meta.Day {
			refs = append(refs, f.Ref)
		}
	}
	if len(refs) == 0 {
		return w, nil
	}
	rows, err := tx.Query(ctx, visiblePosts+`select id from posts where id=any($3)`, r.Job.Expected.Snapshot, r.Meta.Day, refs)
	if err != nil {
		return w, err
	}
	visible := domain.Allowed{}
	var id string
	_, err = pgx.ForEachRow(rows, []any{&id}, func() error {
		visible[id] = true
		return nil
	})
	if err != nil {
		return w, err
	}
	w.Facts = slices.DeleteFunc(w.Facts, func(f domain.Fact) bool {
		return strings.HasPrefix(f.Ref, "E") && !visible[f.Ref]
	})
	return w, nil
}

// Keep aliases and geography on the same historical date. Never copy country
// records (which also contain player addresses) into the public catalog.
func (g *Game) catalog(day string) domain.Scenario {
	s := domain.Scenario{Entities: make(map[string][]string)}
	maps.Copy(s.Entities, g.Scenario.Entities)
	add := func(id string, names ...string) {
		for _, name := range names {
			if name != "" && !slices.Contains(s.Entities[id], name) {
				s.Entities[id] = append(slices.Clone(s.Entities[id]), name)
			}
		}
	}
	for _, c := range g.Scenario.Countries {
		add(c.Code, c.Title)
	}
	for _, p := range g.Scenario.Places {
		if p.From == "" || day < p.From || day > p.Until || p.Source == "" {
			delete(s.Entities, p.ID)
			continue
		}
		s.Places = append(s.Places, p)
		add(p.ID, p.Names...)
	}
	return s
}

func canonical(s domain.Scenario, name string) string {
	if id, ok := s.Resolve(name); ok {
		return id
	}
	return strings.TrimSpace(name)
}

// Each SQL pattern represents one entity with literal alternatives. Word
// boundaries prevent short IDs such as G and ES from matching GB and ESX.
func namePatterns(s domain.Scenario, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		id := canonical(s, name)
		alts := []string{regexp.QuoteMeta(id)}
		for _, alias := range s.Entities[id] {
			if alias != "" && alias != id {
				alts = append(alts, regexp.QuoteMeta(alias))
			}
		}
		out = append(out, `\m(`+strings.Join(alts, "|")+`)\M`)
	}
	return out
}

func mentions(s domain.Scenario, text string) map[string]bool {
	words := func(str string) string {
		fields := strings.FieldsFunc(strings.ToLower(str), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		return " " + strings.Join(fields, " ") + " "
	}
	text = words(text)
	ids := map[string]bool{}
	for id, aliases := range s.Entities {
		for _, name := range append([]string{id}, aliases...) {
			if name != "" && strings.Contains(text, words(name)) {
				ids[id] = true
				break
			}
		}
	}
	return ids
}

const textMatch = `(to_tsvector('russian',body) @@ plainto_tsquery('russian',$3)
	or strpos(lower(body),lower($3))>0)`

// Take each optional slice independently. Deduplicate after applying quotas,
// never by trimming the combined input or evicting current facts.
const contextPosts = `, picks as (
	select id,0 priority from posts where id=any($4)
	union all (select id,1 from posts where id=any($5) or body ~* any($6::text[])` + newest + `limit 6)
	union all (select id,2 from posts where $3<>'' and ` + textMatch + newest + `limit 10)
	union all (select id,3 from posts where $7<>'' and country=$7 and origin='npc'` + newest + `limit 8)
	union all (select id,4 from posts` + newest + `limit 12)
) ` + publicFields + `join (select id,min(priority) priority from picks group by id) picked using(id)
	order by priority,game_day desc,posted_at desc,msg_id desc`

func publicRun(r *Run) bool {
	return r != nil && r.Job != nil && r.Job.GameId == "1" && r.Job.Expected != nil &&
		r.Job.JobId != "" && r.Attempt != "" && r.Meta.Day != "" &&
		(r.Job.Kind == bus.Answer || r.Job.Kind == bus.Battle || r.Job.Kind == bus.NPC)
}

func (g *Game) public(ctx context.Context, tx pgx.Tx, r *Run, query string) (domain.Context, error) {
	if !publicRun(r) {
		return domain.Context{}, ErrInvalid
	}
	w, err := snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Context{}, err
	}
	s := g.catalog(r.Meta.Day)
	c := domain.Context{Version: g.Scenario.Version, Date: r.Meta.Day, State: w.At(r.Meta.Day), Entities: s.Entities, Places: s.Places}
	ids := mentions(s, query)
	if r.Meta.Country != "" {
		ids[r.Meta.Country] = true
	}
	// Preserve the last confirmed predecessor for each affected location
	// even if more than six incidental mentions followed it.
	previous := map[string]domain.Fact{}
	var required, related []string
	for _, f := range c.State {
		if f.Ref != "" {
			required = append(required, f.Ref)
		}
	}
	for _, f := range w.Facts {
		if f.Until == "" || f.Until > c.Date || f.Ref == "" {
			continue
		}
		area := f.Key == "control" || f.Key == "defense"
		owner, _, _ := strings.Cut(f.Subject, ".")
		if ids[f.Subject] || ids[owner] || area && r.Job.Kind == bus.Battle {
			related = append(related, f.Ref)
			if area && (f.Status == "" || f.Status == "known") && f.Until >= previous[f.Subject].Until {
				previous[f.Subject] = f
			}
		}
	}
	for _, f := range previous {
		required = append(required, f.Ref)
	}
	for _, f := range w.Reports {
		if f.Since <= c.Date && (ids[f.Subject] || r.Job.Kind == bus.Battle) {
			related = append(related, f.Ref)
		}
	}
	c.Evidence, err = publicSources(ctx, tx, r, contextPosts, strings.TrimSpace(query), required, related,
		namePatterns(s, slices.Collect(maps.Keys(ids))), r.Meta.Country)
	if err != nil {
		return domain.Context{}, err
	}
	return c, recordPublic(ctx, tx, r, slices.Collect(maps.Keys(c.Allowed())))
}

func recordPublic(ctx context.Context, tx pgx.Tx, r *Run, ids []string) error {
	_, err := tx.Exec(ctx, `insert into public_evidence(job_id,attempt_id,source_id)
		select $1,$2,id from unnest($3::text[]) id where id<>'' on conflict do nothing`, r.Job.JobId, r.Attempt, ids)
	return err
}

// prepare also passes the private round IDs here. Its entire public subset
// has already been registered by public; round grants stay ephemeral.
func (g *Game) register(ctx context.Context, tx pgx.Tx, r *Run, ids []string) error {
	if r.Job.Kind == bus.Battle {
		return nil
	}
	return recordPublic(ctx, tx, r, ids)
}

func allowed(ctx context.Context, tx pgx.Tx, r *Run) (domain.Allowed, error) {
	a := domain.Allowed{}
	rows, err := tx.Query(ctx, `select source_id from public_evidence where job_id=$1 and attempt_id=$2`, r.Job.JobId, r.Attempt)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return a, err
		}
		a[id] = true
	}
	return a, rows.Err()
}

// Only result validation for the frozen battle may use input IDs. In
// particular, get_sources consults only the public registry above.
func (g *Game) allowed(ctx context.Context, tx pgx.Tx, r *Run) (domain.Allowed, error) {
	a, err := allowed(ctx, tx, r)
	if err != nil || r.Job.Kind != bus.Battle {
		return a, err
	}
	round, err := g.battleInput(ctx, tx, r)
	if err != nil {
		return nil, err
	}
	for _, group := range [][]domain.Source{round.A, round.B, round.Unknown, round.Overrides} {
		for _, src := range group {
			a[src.ID] = true
		}
	}
	return a, nil
}

func validTool(name string, args proto.Message) bool {
	if len(args.ProtoReflect().GetUnknown()) != 0 {
		return false
	}
	// Protobuf omits empty lists and nullable fields on the wire. Restore
	// [] / null before validating the same schema the model was given.
	raw, err := (protojson.MarshalOptions{EmitDefaultValues: true}).Marshal(args)
	if err != nil {
		return false
	}
	raw, err = domain.NormalizeToolArgs(name, raw)
	return err == nil && domain.Validate("tool_"+name, raw) == nil
}

func (g *Game) tool(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Read) ([]byte, error) {
	if !publicRun(r) || q.GetScope() == nil || q.Scope.JobId != r.Job.JobId || q.Scope.AttemptId != r.Attempt ||
		!hmac.Equal(q.Scope.Grant, g.grant(r)) || len(q.ProtoReflect().GetUnknown()) != 0 || proto.Size(q) > bus.MaxPayload {
		return nil, ErrInvalid
	}
	if r.code() != bus.OK || time.Now().UnixMilli() >= r.Job.ExpiresAtUnixMs {
		return nil, ErrStale
	}
	if q.GetPlans() != nil || q.GetRestrictions() != nil {
		if r.Job.Kind != bus.NPC || r.Meta.Country == "" {
			return nil, ErrInvalid
		}
		if q.GetRestrictions() != nil {
			return g.restrictions(ctx, tx, r)
		}
	}
	var page domain.Page
	var err error
	switch {
	case q.GetState() != nil && validTool("read_state", q.GetState()):
		page, err = g.readState(ctx, tx, r, q.GetState())
	case q.GetSearch() != nil && validTool("search_events", q.GetSearch()):
		page, err = g.readSearch(ctx, tx, r, q.GetSearch())
	case q.GetSources() != nil && validTool("get_sources", q.GetSources()):
		page, err = g.readSources(ctx, tx, r, q.GetSources())
	case q.GetPlans() != nil && validTool("read_plans", q.GetPlans()):
		page, err = g.readPlans(ctx, tx, r)
	case q.GetBattles() != nil && validTool("read_battles", q.GetBattles()):
		page, err = g.readBattles(ctx, tx, r, q.GetBattles())
	case q.GetGeography() != nil && validTool("read_map", q.GetGeography()):
		page, err = g.readMap(ctx, tx, r, q.GetGeography())
	default:
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(page)
	if err != nil || len(data) > 256<<10 {
		return nil, ErrInvalid
	}
	if err = recordPublic(ctx, tx, r, slices.Collect(maps.Keys(page.Allowed()))); err != nil {
		return nil, err
	}
	return data, nil
}

func (g *Game) readState(ctx context.Context, tx pgx.Tx, r *Run, q *pb.State) (domain.Page, error) {
	w, err := snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	s := g.catalog(r.Meta.Day)
	want := map[string]bool{}
	for _, name := range q.Subjects {
		want[canonical(s, name)] = true
	}
	keyAliases := map[string]string{
		"охрана": "defense", "оборона": "defense", "защита": "defense", "defense_state": "defense",
		"контроль": "control", "численность": "personnel", "люди": "personnel", "этап": "stage",
		"статус": "status", "стороны": "parties", "сторона": "parties", "договор": "status",
		"премьер": "prime_minister", "правительство": "prime_minister",
	}
	keys := map[string]bool{}
	for _, k := range q.Keys {
		if v, ok := keyAliases[strings.ToLower(k)]; ok {
			k = v
		}
		keys[k] = true
	}
	var items []domain.Fact
	for _, f := range w.At(r.Meta.Day) {
		owner, _, _ := strings.Cut(f.Subject, ".")
		if (want[f.Subject] || want[owner]) && (len(keys) == 0 || keys[f.Key]) {
			items = append(items, f)
		}
	}
	return domain.Page{State: items}, nil
}

// Offsets are stable inside an immutable snapshot. The token carries only an
// offset and a MAC, never the scope, input text or a Telegram identifier.
func (g *Game) searchCursor(r *Run, q *pb.Search, offset uint32) string {
	data := binary.BigEndian.AppendUint32(nil, offset)
	mac := hmac.New(sha256.New, g.key[:])
	mac.Write(data)
	_, _ = fmt.Fprintf(mac, "search:%s:%s:%d:%s:%q:%q", r.Job.JobId, r.Attempt, r.Job.Expected.Snapshot, r.Meta.Day, q.Query, q.Entities)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(data))
}

func (g *Game) readSearch(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Search) (domain.Page, error) {
	if strings.TrimSpace(q.Query) == "" {
		return domain.Page{}, ErrInvalid
	}
	var offset uint32
	if q.Cursor != nil {
		raw, err := base64.RawURLEncoding.DecodeString(*q.Cursor)
		if err != nil || len(raw) != 4+sha256.Size {
			return domain.Page{}, ErrInvalid
		}
		offset = binary.BigEndian.Uint32(raw)
		if !hmac.Equal([]byte(g.searchCursor(r, q, offset)), []byte(*q.Cursor)) {
			return domain.Page{}, ErrInvalid
		}
	}
	s := g.catalog(r.Meta.Day)
	var names []string
	if id, ok := s.Resolve(q.Query); ok {
		names = namePatterns(s, []string{id})
	}
	items, err := publicSources(ctx, tx, r, publicFields+`
		where (`+textMatch+` or (country||' '||body) ~* any($4::text[]))
		and (country||' '||body) ~* all($5::text[])`+newest+`limit 11 offset $6`,
		q.Query, names, namePatterns(s, q.Entities), offset)
	if err != nil {
		return domain.Page{}, err
	}
	page := domain.Page{Sources: items}
	if len(items) > 10 {
		page.Sources = items[:10]
		next := g.searchCursor(r, q, offset+10)
		page.Next = &next
	}
	return page, nil
}

func (g *Game) readSources(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Sources) (domain.Page, error) {
	a, err := allowed(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	var ids []string
	for _, id := range q.Ids {
		if a[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return domain.Page{}, nil
	}
	sources, err := publicSources(ctx, tx, r, publicFields+`where id=any($3) order by array_position($3::text[],id)`, ids)
	if err != nil {
		return domain.Page{}, err
	}
	page := domain.Page{Sources: sources}
	for _, f := range g.Scenario.Initial().At(r.Meta.Day) {
		if slices.Contains(ids, f.Ref) {
			page.Sources = append(page.Sources, domain.Source{ID: f.Ref, Text: f.Quote, Date: f.Since})
		}
	}
	for _, p := range g.catalog(r.Meta.Day).Places {
		if slices.Contains(ids, p.ID) {
			page.Places = append(page.Places, p)
		}
	}
	return page, nil
}

func (g *Game) readPlans(ctx context.Context, tx pgx.Tx, r *Run) (domain.Page, error) {
	country := r.Meta.Country
	w, err := snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	state := w.At(r.Meta.Day)
	shared, closed := map[string]bool{}, map[string]bool{}
	for _, f := range state {
		switch f.Key {
		case "parties":
			for _, party := range strings.Split(f.Value, ",") {
				if strings.TrimSpace(party) == country {
					shared[f.Subject] = true
				}
			}
		case "stage", "status":
			closed[f.Subject] = f.Value == "completed" || f.Value == "ended" || f.Value == "revoked"
		}
	}
	var items []domain.Fact
	for _, f := range state {
		owner, _, _ := strings.Cut(f.Subject, ".")
		if closed[f.Subject] || owner != country && !shared[f.Subject] {
			continue
		}
		switch f.Key {
		case "stage", "promised_by", "policy", "parties", "status":
			items = append(items, f)
		}
	}
	return domain.Page{State: items}, nil
}

func (g *Game) readBattles(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Battles) (domain.Page, error) {
	names := slices.Clone(q.Parties)
	if region := strings.TrimSpace(q.GetRegion()); region != "" {
		names = append(names, region)
	}
	// Include published outcomes even when extraction left the text unresolved.
	const outcomes = `where (country||' '||body) ~* all($3::text[]) and (
		body ~* '\m(итог[иа]? (боя|битвы|сражения)|после боя|потерял[аио]?|удержал[аио]?|захвачен[аыо]?|взят[аыо]?|занят[аыо]?|отступил[аио]?)\M'
		or body ~* '\m(бой|битва|сражение)\M.{0,80}\m(завершил|закончил|окончен|заверш[её]н|побед|поражени)'
		or exists (select 1 from effect_set e cross join lateral jsonb_array_elements(e.effects) x
			where e.game_id=1 and e.msg_id=posts.msg_id and e.rev=posts.rev and e.generation=posts.generation
			and (x->>'key' in ('control','defense','state')
				or x->>'key' in ('personnel','operational_aircraft') and x->>'op' in ('add','report'))))`
	items, err := publicSources(ctx, tx, r, publicFields+outcomes+newest+`limit 6`, namePatterns(g.catalog(r.Meta.Day), names))
	return domain.Page{Sources: items}, err
}

func (g *Game) readMap(ctx context.Context, tx pgx.Tx, r *Run, q *pb.MapQuery) (domain.Page, error) {
	s := g.catalog(r.Meta.Day)
	want := map[string]bool{}
	for _, name := range q.Places {
		want[canonical(s, name)] = true
	}
	var page domain.Page
	for _, p := range s.Places {
		if want[p.ID] {
			page.Places = append(page.Places, p)
		}
	}
	if len(page.Places) == 0 {
		return page, nil
	}
	w, err := snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	for _, f := range w.At(r.Meta.Day) {
		if (f.Key == "control" || f.Key == "defense") && slices.ContainsFunc(page.Places, func(p domain.Place) bool { return p.ID == f.Subject }) {
			page.State = append(page.State, f)
		}
	}
	return page, nil
}

func (g *Game) restrictions(ctx context.Context, tx pgx.Tx, r *Run) ([]byte, error) {
	if r.Meta.Country == "" {
		return nil, ErrInvalid
	}
	rows, err := tx.Query(ctx, `select id::text,rev,body,coalesce(array_to_string(parties,','),'') from restricted_note
		where game_id=1 and not disabled and start_day<=$1::date and (end_day is null or end_day>=$1::date)
		and ($2 = any(country_scopes)) order by start_day,id,rev`, r.Meta.Day, r.Meta.Country)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Source
	for rows.Next() {
		var id string
		var rev int64
		var body, parties string
		if err := rows.Scan(&id, &rev, &body, &parties); err != nil {
			return nil, err
		}
		out = append(out, domain.Source{ID: fmt.Sprintf("S%s.%d", strings.ReplaceAll(id, "-", "")[:8], rev), Text: body, Country: r.Meta.Country, Date: r.Meta.Day})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(domain.Page{Sources: out})
}
