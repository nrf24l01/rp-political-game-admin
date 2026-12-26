package game

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
)

func (g *Game) day(ctx context.Context, tx pgx.Tx) (string, error) {
	var day string
	err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day)
	return day, err
}

// public builds the bounded open context for one run. It never touches private tables.
func (g *Game) public(ctx context.Context, tx pgx.Tx, r *Run, query string) (domain.Context, error) {
	day := r.Meta.Day
	if day == "" {
		var err error
		if day, err = g.day(ctx, tx); err != nil {
			return domain.Context{}, err
		}
	}
	var state domain.World
	err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 order by seq desc limit 1`).Scan(&state)
	if err != nil && err != pgx.ErrNoRows {
		return domain.Context{}, err
	}
	c := domain.Context{Version: g.Scenario.Version, Date: day, State: state.At(day), Entities: g.Scenario.Entities, Places: g.Scenario.Places}
	c.Evidence, err = g.evidence(ctx, tx, day, query, 0, nil)
	if err != nil {
		return domain.Context{}, err
	}
	if len(c.Evidence) < 12 {
		recent, err := g.evidence(ctx, tx, day, "", 0, nil)
		if err != nil {
			return domain.Context{}, err
		}
		seen := map[string]bool{}
		for _, s := range c.Evidence {
			seen[s.ID] = true
		}
		for _, s := range recent {
			if !seen[s.ID] {
				c.Evidence = append(c.Evidence, s)
				seen[s.ID] = true
			}
		}
	}
	if len(c.Evidence) > 12 {
		c.Evidence = c.Evidence[:12]
	}
	return c, nil
}

func (g *Game) evidence(ctx context.Context, tx pgx.Tx, day, query string, cursor int64, entities []string) ([]domain.Source, error) {
	_ = entities
	var rows pgx.Rows
	var err error
	if query == "" {
		rows, err = tx.Query(ctx, `select msg_id,rev,body,game_day::text from (
			select distinct on (msg_id) msg_id,rev,body,game_day,posted_at,voided
			from pub_revision where game_id=1 and game_day<=$1 order by msg_id,rev desc
		) r where not r.voided and msg_id>$2 order by r.game_day desc,r.posted_at desc,r.msg_id desc limit 10`, day, cursor)
	} else {
		rows, err = tx.Query(ctx, `select msg_id,rev,body,game_day::text from (
			select distinct on (msg_id) msg_id,rev,body,game_day,posted_at,voided
			from pub_revision where game_id=1 and game_day<=$1 order by msg_id,rev desc
		) r where not r.voided and msg_id>$2
			and (to_tsvector('russian',r.body) @@ plainto_tsquery('russian',$3) or r.body ilike '%'||$3||'%')
			order by r.msg_id,r.rev limit 10`, day, cursor, query)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Source
	for rows.Next() {
		var id, rev int64
		var s domain.Source
		if err := rows.Scan(&id, &rev, &s.Text, &s.Date); err != nil {
			return nil, err
		}
		s.ID = fmt.Sprintf("E%d.%d", id, rev)
		out = append(out, s)
	}
	return out, rows.Err()
}

func (g *Game) register(ctx context.Context, tx pgx.Tx, r *Run, ids []string) error {
	if r == nil || r.Job == nil || r.Job.JobId == "" {
		return nil
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `insert into public_evidence(job_id,attempt_id,source_id) values($1,$2,$3) on conflict do nothing`, r.Job.JobId, r.Attempt, id); err != nil {
			return err
		}
	}
	return nil
}

func (g *Game) allowed(ctx context.Context, tx pgx.Tx, r *Run) (domain.Allowed, error) {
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

func (g *Game) tool(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Read) ([]byte, error) {
	var page domain.Page
	var err error
	switch {
	case q.GetState() != nil:
		page, err = g.readState(ctx, tx, r, q.GetState())
	case q.GetSearch() != nil:
		page, err = g.readSearch(ctx, tx, r, q.GetSearch())
	case q.GetSources() != nil:
		page, err = g.readSources(ctx, tx, r, q.GetSources())
	case q.GetPlans() != nil:
		page, err = g.readPlans(ctx, tx, r)
	case q.GetBattles() != nil:
		page, err = g.readBattles(ctx, tx, r, q.GetBattles())
	case q.GetGeography() != nil:
		page, err = g.readMap(ctx, tx, r, q.GetGeography())
	case q.GetRestrictions() != nil:
		page, err = g.restrictions(ctx, tx, r)
	default:
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(page)
}

func (g *Game) readState(ctx context.Context, tx pgx.Tx, r *Run, q *pb.State) (domain.Page, error) {
	var w domain.World
	if err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 order by seq desc limit 1`).Scan(&w); err != nil {
		return domain.Page{}, err
	}
	want := map[string]bool{}
	for _, s := range q.Subjects {
		if id, ok := g.Scenario.Resolve(s); ok {
			want[id] = true
		}
		want[s] = true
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
	var refs []string
	for _, f := range w.At(r.Meta.Day) {
		if (len(want) == 0 || want[f.Subject]) && (len(keys) == 0 || keys[f.Key]) {
			items = append(items, f)
			if f.Ref != "" {
				refs = append(refs, f.Ref)
			}
			if f.Status != "" && f.Status != "known" && f.Ref != "" {
				refs = append(refs, f.Ref)
			}
		}
	}
	if err := g.register(ctx, tx, r, refs); err != nil {
		return domain.Page{}, err
	}
	return domain.Page{State: items}, nil
}

func (g *Game) readSearch(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Search) (domain.Page, error) {
	var cursor int64
	if q.Cursor != nil && *q.Cursor != "" {
		if _, err := fmt.Sscanf(*q.Cursor, "E%d", &cursor); err != nil {
			return domain.Page{}, ErrInvalid
		}
	}
	items, err := g.evidence(ctx, tx, r.Meta.Day, q.Query, cursor, q.Entities)
	if err != nil {
		return domain.Page{}, err
	}
	var refs []string
	for _, s := range items {
		refs = append(refs, s.ID)
	}
	if err := g.register(ctx, tx, r, refs); err != nil {
		return domain.Page{}, err
	}
	var page domain.Page
	page.Sources = items
	if len(items) == 10 {
		next := items[len(items)-1].ID
		page.Next = &next
	}
	return page, nil
}

func (g *Game) readSources(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Sources) (domain.Page, error) {
	allowed, err := g.allowed(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	var out []domain.Source
	for _, id := range q.Ids {
		if !allowed[id] {
			continue
		}
		var msg, rev int64
		if _, err := fmt.Sscanf(id, "E%d.%d", &msg, &rev); err != nil {
			continue
		}
		var s domain.Source
		s.ID = id
		err := tx.QueryRow(ctx, `select body,game_day::text from pub_revision where game_id=1 and msg_id=$1 and rev=$2 and not voided`, msg, rev).Scan(&s.Text, &s.Date)
		if err == nil {
			out = append(out, s)
		}
	}
	return domain.Page{Sources: out}, nil
}

func (g *Game) readPlans(ctx context.Context, tx pgx.Tx, r *Run) (domain.Page, error) {
	country := r.Meta.Country
	if country == "" {
		return domain.Page{}, ErrInvalid
	}
	var w domain.World
	if err := tx.QueryRow(ctx, `select facts from snapshot where game_id=1 order by seq desc limit 1`).Scan(&w); err != nil {
		return domain.Page{}, err
	}
	var items []domain.Fact
	var refs []string
	for _, f := range w.At(r.Meta.Day) {
		if strings.HasPrefix(f.Subject, country) || f.Subject == "AG8" || f.Key == "status" || f.Key == "parties" {
			items = append(items, f)
			if f.Ref != "" {
				refs = append(refs, f.Ref)
			}
		}
	}
	if err := g.register(ctx, tx, r, refs); err != nil {
		return domain.Page{}, err
	}
	return domain.Page{State: items}, nil
}

func (g *Game) readBattles(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Battles) (domain.Page, error) {
	query := "бой"
	if q.Region != nil {
		query = *q.Region
	}
	items, err := g.evidence(ctx, tx, r.Meta.Day, query, 0, q.Parties)
	if err != nil {
		return domain.Page{}, err
	}
	var refs []string
	for _, s := range items {
		refs = append(refs, s.ID)
	}
	if err := g.register(ctx, tx, r, refs); err != nil {
		return domain.Page{}, err
	}
	return domain.Page{Sources: items}, nil
}

func (g *Game) readMap(ctx context.Context, tx pgx.Tx, r *Run, q *pb.MapQuery) (domain.Page, error) {
	want := map[string]bool{}
	for _, p := range q.Places {
		want[p] = true
	}
	var places []domain.Place
	for _, p := range g.Scenario.Places {
		if len(want) == 0 || want[p.ID] {
			places = append(places, p)
		}
	}
	var w domain.World
	_ = tx.QueryRow(ctx, `select facts from snapshot where game_id=1 order by seq desc limit 1`).Scan(&w)
	var facts []domain.Fact
	var refs []string
	for _, f := range w.At(r.Meta.Day) {
		if f.Key == "control" || f.Key == "defense" {
			facts = append(facts, f)
			if f.Ref != "" {
				refs = append(refs, f.Ref)
			}
		}
	}
	for _, p := range places {
		refs = append(refs, p.ID)
	}
	if err := g.register(ctx, tx, r, refs); err != nil {
		return domain.Page{}, err
	}
	return domain.Page{Places: places, State: facts}, nil
}

func (g *Game) restrictions(ctx context.Context, tx pgx.Tx, r *Run) (domain.Page, error) {
	if r.Meta.Country == "" {
		return domain.Page{}, ErrInvalid
	}
	rows, err := tx.Query(ctx, `select id::text,rev,body,coalesce(array_to_string(parties,','),'') from restricted_note
		where game_id=1 and not disabled and start_day<=$1::date and (end_day is null or end_day>=$1::date)
		and ($2 = any(country_scopes)) order by start_day,id,rev`, r.Meta.Day, r.Meta.Country)
	if err != nil {
		return domain.Page{}, err
	}
	defer rows.Close()
	var out []domain.Source
	for rows.Next() {
		var id string
		var rev int64
		var body, parties string
		if err := rows.Scan(&id, &rev, &body, &parties); err != nil {
			return domain.Page{}, err
		}
		out = append(out, domain.Source{ID: fmt.Sprintf("S%s.%d", strings.ReplaceAll(id, "-", "")[:8], rev), Text: body, Country: r.Meta.Country, Date: r.Meta.Day})
	}
	return domain.Page{Sources: out}, rows.Err()
}
