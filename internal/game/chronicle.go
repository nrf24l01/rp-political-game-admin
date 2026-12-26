package game

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"time"
)

type Post struct {
	ID, User, Update           int64
	Body, Origin, Country, Day string
	Sent, Edited               time.Time
	Void                       bool
}
type projection struct {
	World   domain.World
	Sources map[string]int64
	Blocked bool
}

func (g *Game) Init(ctx context.Context) error {
	err := g.DB.QueryRow(ctx, `select data from scenario order by imported_at desc limit 1`).Scan(&g.Scenario)
	if errors.Is(err, pgx.ErrNoRows) {
		g.Scenario, err = domain.LoadScenario(g.Config.Scenario)
	}
	if err != nil {
		return err
	}
	s := g.Scenario
	g.Hooks = Hooks{Prepare: g.prepare, Apply: g.apply, Current: g.check, Read: g.tool, Reserve: g.reserve, Notify: g.notify}
	return g.transaction(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `insert into game(id,tg_chat,events_thread,admin_user,tz,game_day,config)
   values(1,$1,0,$2,$3,$4,$5) on conflict(id) do nothing`, g.Config.Chat, g.Config.Admin, g.Config.TZ, s.Day, map[string]string{"version": s.Version})
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var match bool
			if err = tx.QueryRow(ctx, `select tg_chat=$1 and admin_user=$2 and config->>'version'=$3 from game where id=1`, g.Config.Chat, g.Config.Admin, s.Version).Scan(&match); err != nil {
				return err
			}
			if !match {
				return errors.New("installation_mismatch")
			}
			// NPC country list is managed by the admin in Telegram after start;
			// config.yml is only the initial default for a fresh installation.
			return nil
		}
		if _, err = tx.Exec(ctx, `insert into scenario(version,data) values($1,$2)`, s.Version, s); err != nil {
			return err
		}
		npcList, err := g.npcCountryList()
		if err != nil {
			return err
		}
		orderMap := map[string]int{}
		enabled := map[string]bool{}
		for i, code := range npcList {
			orderMap[code] = i + 1
			enabled[code] = true
		}
		for _, c := range s.Countries {
			var order *int
			on := false
			if c.Player == 0 {
				if n, ok := orderMap[c.Code]; ok {
					v := n
					order = &v
					on = true
				}
			}
			if _, err = tx.Exec(ctx, `insert into country(game_id,code,title,player_id,npc_order,active,npc_enabled,profile)
				values(1,$1,$2,nullif($3::bigint,0),$4,true,$5,$6)`, c.Code, c.Title, c.Player, order, on, map[string]string{"text": c.Profile}); err != nil {
				return err
			}
		}
		for _, p := range s.Places {
			if _, err = tx.Exec(ctx, `insert into geo values($1,$2,$3,$4,$5,$6,$7)`, s.Version, p.ID, p.Names, p.From, p.Until, p.Source, p); err != nil {
				return err
			}
		}
		state := projection{World: s.Initial(), Sources: map[string]int64{}}
		if _, err = tx.Exec(ctx, `insert into projection values(1,0,$1)`, state); err != nil {
			return err
		}
		return publishSnapshot(ctx, tx, 0, state)
	})
}

// npcCountryList returns the configured NPC countries in schedule order.
// nil config means all scenario NPC countries; an empty list disables NPC.
func (g *Game) npcCountryList() ([]string, error) {
	byCode := map[string]domain.Country{}
	var all []string
	for _, c := range g.Scenario.Countries {
		byCode[c.Code] = c
		if c.Player == 0 {
			all = append(all, c.Code)
		}
	}
	if g.Config.NPCCountries == nil {
		return all, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(g.Config.NPCCountries))
	for _, code := range g.Config.NPCCountries {
		c, ok := byCode[code]
		if !ok {
			return nil, errors.New("unknown_npc_country:" + code)
		}
		if c.Player != 0 {
			return nil, errors.New("npc_country_is_player:" + code)
		}
		if seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return out, nil
}

func publishSnapshot(ctx context.Context, tx pgx.Tx, head int64, state projection) error {
	var day string
	if err := tx.QueryRow(ctx, `update game set ready=$1,blocked=$2 where id=1 and head>=$1 and ready<=$1 returning game_day::text`, head, state.Blocked).Scan(&day); err != nil {
		return err
	}
	var plans []domain.Fact
	for _, f := range state.World.At(day) {
		switch f.Key {
		case "stage", "status", "promised_by", "parties":
			plans = append(plans, f)
		}
	}
	_, err := tx.Exec(ctx, `insert into snapshot(game_id,seq,game_day,facts,plans,source_map) values(1,$1,$2,$3,$4,$5)`, head, day, state.World, plans, state.Sources)
	return err
}
func ref(id, rev int64) string { return fmt.Sprintf("E%d.%d", id, rev) }

// appendPost is called only with a group Message, an authenticated import or an explicit void.
func (g *Game) appendPost(ctx context.Context, tx pgx.Tx, p Post) error {
	var rev, lastUpdate int64
	var old string
	var edited *time.Time
	var void bool
	err := tx.QueryRow(ctx, `select rev,body,posted_at,edited_at,game_day::text,update_id,voided from pub_revision where game_id=1 and msg_id=$1 order by rev desc limit 1`, p.ID).Scan(&rev, &old, &p.Sent, &edited, &p.Day, &lastUpdate, &void)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if rev > 0 && !p.Void && (void || p.Origin == "import" || old == p.Body || p.Edited.IsZero() || edited != nil && (p.Edited.Before(*edited) || p.Edited.Equal(*edited) && p.Update <= lastUpdate)) {
		return nil
	}
	if p.Void && (rev == 0 || void) {
		return nil
	}
	if p.Void {
		p.Body = old
	}
	var head, gen int64
	var today string
	if err = tx.QueryRow(ctx, `update game set head=head+1 where id=1 returning head,generation,game_day::text`).Scan(&head, &gen, &today); err != nil {
		return err
	}
	if p.Day == "" {
		p.Day = today
	}
	var outOfOrder bool
	if err = tx.QueryRow(ctx, `select exists(select 1 from pub_revision where game_id=1 and (game_day,posted_at,msg_id)>($1,$2,$3))`, p.Day, p.Sent, p.ID).Scan(&outOfOrder); err != nil {
		return err
	}
	var edit *time.Time
	if !p.Edited.IsZero() {
		edit = &p.Edited
	}
	_, err = tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,edited_at,game_day,author_id,origin,body,voided,country,update_id)
 values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,nullif($11,''),$12)`, p.ID, rev+1, head, p.Sent, edit, p.Day, p.User, p.Origin, p.Body, p.Void, p.Country, p.Update)
	if err != nil {
		return err
	}
	event := "new"
	if rev > 0 {
		event = "edit"
	}
	if p.Void {
		event = "void"
	}
	metrics.Messages.WithLabelValues(p.Origin, event).Inc()
	audit.PublicPost(p.ID, rev+1, head, p.Origin, strconv.FormatInt(p.User, 10), p.Day, event, p.Body, p.Update)
	if outOfOrder || rev > 0 {
		return g.rebuild(ctx, tx, head)
	}
	var position int64
	if err = tx.QueryRow(ctx, `select count(distinct msg_id) from pub_revision where game_id=1 and msg_id not in (select msg_id from pub_revision where voided)`).Scan(&position); err != nil {
		return err
	}
	return scheduleExtract(ctx, tx, gen, Meta{Msg: p.ID, Rev: 1, Day: p.Day, Position: position, Target: head})
}
func scheduleExtract(ctx context.Context, tx pgx.Tx, gen int64, m Meta) error {
	_, err := enqueue(ctx, tx, bus.Extract, ref(m.Msg, m.Rev), gen, &pb.Versions{Snapshot: uint64(m.Position - 1), InputRevision: uint64(m.Rev)}, m, time.Now().Add(7*24*time.Hour))
	return err
}

const activePosts = `(select distinct on(msg_id) msg_id,rev,body,game_day,posted_at,country,voided,origin from pub_revision where game_id=1 order by msg_id,rev desc) p`

func (g *Game) rebuild(ctx context.Context, tx pgx.Tx, head int64) error {
	var gen int64
	if err := tx.QueryRow(ctx, `update game set generation=generation+1 where id=1 returning generation`).Scan(&gen); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update job set status='superseded' where kind='extract' and status in ('pending','active')`); err != nil {
		return err
	}
	state := projection{World: g.Scenario.Initial(), Sources: map[string]int64{}}
	if _, err := tx.Exec(ctx, `insert into projection values($1,0,$2)`, gen, state); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `select msg_id,rev,game_day::text from `+activePosts+` where not voided order by game_day,posted_at,msg_id`)
	if err != nil {
		return err
	}
	metas, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Meta, error) {
		var m Meta
		err := row.Scan(&m.Msg, &m.Rev, &m.Day)
		return m, err
	})
	if err != nil {
		return err
	}
	audit.Rebuild(gen, head, len(metas), "edit_or_void")
	if len(metas) == 0 {
		return publishSnapshot(ctx, tx, head, state)
	}
	for i, m := range metas {
		m.Position = int64(i + 1)
		if i == len(metas)-1 {
			m.Target = head
		}
		if err = scheduleExtract(ctx, tx, gen, m); err != nil {
			return err
		}
	}
	return nil
}
func source(ctx context.Context, tx pgx.Tx, m Meta) (domain.Source, error) {
	s := domain.Source{ID: ref(m.Msg, m.Rev), Date: m.Day}
	err := tx.QueryRow(ctx, `select body,coalesce(country,'') from pub_revision where game_id=1 and msg_id=$1 and rev=$2 and not voided`, m.Msg, m.Rev).Scan(&s.Text, &s.Country)
	return s, err
}
func extraction(v *pb.Extraction) domain.Extraction {
	x := domain.Extraction{Effects: []domain.Effect{}, Unresolved: append([]string{}, v.Unresolved...)}
	for _, e := range v.Effects {
		x.Effects = append(x.Effects, domain.Effect{Subject: e.Subject, Key: e.Key, Value: e.Value, Op: e.Op, At: e.At, Quote: e.Quote})
	}
	return x
}
func (g *Game) apply(ctx context.Context, tx pgx.Tx, r *Run, v *pb.PublicResult) (func(), error) {
	if v.GetNpc() != nil {
		return nil, g.preparePost(ctx, tx, r, v.GetNpc())
	}
	var state projection
	m := r.Meta
	if err := tx.QueryRow(ctx, `select state from projection where generation=$1 and position=$2`, r.Generation, m.Position-1).Scan(&state); err != nil {
		return nil, err
	}
	s, err := source(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	x := extraction(v.GetExtraction())
	data, err := json.Marshal(x)
	if err != nil || domain.Validate("extract", data) != nil {
		return nil, ErrInvalid
	}
	var fix domain.Extraction
	err = tx.QueryRow(ctx, `select data from correction where msg_id=$1 and rev=$2 order by generation desc limit 1`, m.Msg, m.Rev).Scan(&fix)
	if err == nil {
		x = fix
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if strings.HasPrefix(s.Text, "[media]") {
		x = domain.Extraction{Unresolved: []string{s.Text}}
	}
	if err = state.World.Apply(s, x, g.Scenario.Entities); err != nil {
		return nil, ErrInvalid
	}
	state.Sources[s.ID] = r.Generation
	partial := len(x.Unresolved) > 0
	if partial {
		metrics.ExtractPartial.Inc()
	}
	summary := make([]string, 0, len(x.Effects))
	for _, e := range x.Effects {
		summary = append(summary, e.Subject+"."+e.Key+"="+e.Op+":"+e.Value)
	}
	audit.Extraction(m.Msg, m.Rev, r.Generation, len(x.Effects), len(x.Unresolved), strings.Join(summary, "; "))
	state.Blocked = state.Blocked || partial
	_, err = tx.Exec(ctx, `insert into effect_set(game_id,msg_id,rev,generation,input_hash,bundle,effects,unresolved) values(1,$1,$2,$3,$4,$5,$6,$7)`, m.Msg, m.Rev, r.Generation, fmt.Sprintf("%x", sha256.Sum256([]byte(s.Text))), bus.Bundle, append([]domain.Effect{}, x.Effects...), append([]string{}, x.Unresolved...))
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `update projection set state=$1,position=$2 where generation=$3`, state, m.Position, r.Generation); err != nil {
		return nil, err
	}
	if m.Target > 0 {
		if err = publishSnapshot(ctx, tx, m.Target, state); err != nil {
			return nil, err
		}
	}
	return func() {
		if m.Target > 0 {
			g.mark(m.Msg, partial)
		}
	}, nil
}
