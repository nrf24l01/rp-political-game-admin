package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type battleRow struct {
	Thread, Round, No, Cutoff, Version int64
	PartyA, PartyB, Status             string
}

func (g *Game) battle(ctx context.Context, tx pgx.Tx, thread int64) (*battleRow, error) {
	b := &battleRow{}
	err := tx.QueryRow(ctx, `select thread_id,round_no,battle_no,coalesce(cutoff,0),version,coalesce(party_a,''),coalesce(party_b,''),status
		from battle where game_id=1 and thread_id=$1 order by round_no desc limit 1`, thread).
		Scan(&b.Thread, &b.Round, &b.No, &b.Cutoff, &b.Version, &b.PartyA, &b.PartyB, &b.Status)
	return b, err
}

// registerThread binds a forum thread to a battle without touching its buffered messages.
func (g *Game) registerThread(ctx context.Context, tx pgx.Tx, thread int64, partyA, partyB string) (*battleRow, error) {
	if b, err := g.battle(ctx, tx, thread); err == nil {
		return b, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var no int64
	if err := tx.QueryRow(ctx, `select coalesce(max(battle_no),0)+1 from battle where game_id=1`).Scan(&no); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version)
		values(1,$1,1,$2,nullif($3,''),nullif($4,''),'open',0)`, thread, no, partyA, partyB); err != nil {
		return nil, err
	}
	metrics.BattleRounds.WithLabelValues("opened").Inc()
	audit.Battle(no, 1, thread, "opened", "open", partyA, partyB, 0)
	return g.battle(ctx, tx, thread)
}

func (g *Game) appendBattleInput(ctx context.Context, tx pgx.Tx, thread, msg, user int64, side, body string, sent time.Time, edited *time.Time, update int64) error {
	b, err := g.battle(ctx, tx, thread)
	if err != nil {
		return err
	}
	if b.Status != "open" {
		return errors.New("round_frozen")
	}
	if b.PartyA != "" || b.PartyB != "" {
		if side == "" {
			var country string
			if err := tx.QueryRow(ctx, `select coalesce(c.code,'') from country c where c.game_id=1 and c.player_id=$1 order by c.code limit 1`, user).Scan(&country); err == nil {
				switch country {
				case b.PartyA:
					side = "A"
				case b.PartyB:
					side = "B"
				}
			}
		}
	}
	if side == "" {
		side = "unknown"
	}
	var rev int64
	err = tx.QueryRow(ctx, `select coalesce(max(rev),0)+1 from battle_input where game_id=1 and thread_id=$1 and round_no=$2 and msg_id=$3`, thread, b.Round, msg).Scan(&rev)
	if err != nil {
		return err
	}
	var sourceChat int64
	_ = tx.QueryRow(ctx, `select tg_chat from game where id=1`).Scan(&sourceChat)
	_, err = tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,sent_at,edited_at,update_id,author_id)
		values(1,$1,$2,$3,$4,$5,0,$6,$7,$8,$9,$10,$11)
		on conflict(game_id,thread_id,round_no,source_chat,msg_id,rev,part_no) do update set body=excluded.body,edited_at=excluded.edited_at
		where battle_input.edited_at is null or excluded.edited_at >= battle_input.edited_at`,
		thread, b.Round, msg, rev, sourceChat, side, body, sent, edited, update, user)
	if err == nil {
		audit.BattleInput(thread, int64(b.Round), msg, rev, user, side, edited != nil)
	}
	return err
}

// freezeRound snapshots exact revisions and opens one calculation attempt.
func (g *Game) freezeRound(ctx context.Context, tx pgx.Tx, thread int64) (*pb.Job, error) {
	return g.freezeRoundMode(ctx, tx, thread, false)
}

// rerunRound starts a new calculation for already frozen inputs (for example
// after an unknown or failed private delivery). It refuses when a calculation
// is already in flight.
func (g *Game) rerunRound(ctx context.Context, tx pgx.Tx, thread int64) (*pb.Job, error) {
	b, err := g.battle(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if b.Status != "frozen" {
		return nil, errors.New("round_not_frozen")
	}
	var running bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from job where kind='battle' and status in ('pending','active','sending')
		and (meta->>'Thread')::bigint=$1 and (meta->>'Round')::bigint=$2)`, thread, b.Round).Scan(&running); err != nil {
		return nil, err
	}
	if running {
		return nil, errors.New("already_running")
	}
	return g.freezeRoundMode(ctx, tx, thread, true)
}

func (g *Game) freezeRoundMode(ctx context.Context, tx pgx.Tx, thread int64, rerun bool) (*pb.Job, error) {
	b, err := g.battle(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if b.Status != "open" && (!rerun || b.Status != "frozen") {
		return nil, errors.New("round_not_open")
	}
	var count int
	if err := tx.QueryRow(ctx, `select count(*) from battle_input where game_id=1 and thread_id=$1 and round_no=$2`, thread, b.Round).Scan(&count); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, errors.New("no_inputs")
	}
	rows, err := tx.Query(ctx, `select distinct on (msg_id,part_no) msg_id,rev,side from battle_input
		where game_id=1 and thread_id=$1 and round_no=$2 order by msg_id,part_no,rev desc`, thread, b.Round)
	if err != nil {
		return nil, err
	}
	type rev struct {
		Msg, Rev int64
		Side     string
	}
	var revs []rev
	for rows.Next() {
		var v rev
		if err := rows.Scan(&v.Msg, &v.Rev, &v.Side); err != nil {
			rows.Close()
			return nil, err
		}
		revs = append(revs, v)
	}
	rows.Close()
	data, _ := json.Marshal(revs)
	frozenID := uuid.NewString()
	var day string
	if err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `insert into frozen values($1,$2,$3,$4,$5,'scenario')`, frozenID, thread, b.Round, data, day); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `update battle set status='frozen',cutoff=version+1,version=version+1 where game_id=1 and thread_id=$1 and round_no=$2`, thread, b.Round); err != nil {
		return nil, err
	}
	metrics.BattleRounds.WithLabelValues("frozen").Inc()
	audit.Battle(b.No, b.Round, thread, "frozen", "frozen", b.PartyA, b.PartyB, count)
	var head, access, config int64
	if err := tx.QueryRow(ctx, `select head,access_revision,config_revision from game where id=1`).Scan(&head, &access, &config); err != nil {
		return nil, err
	}
	return enqueueWithInput(ctx, tx, bus.Battle, frozenID, frozenID, 1, &pb.Versions{Snapshot: uint64(head), AccessRevision: uint64(access), InputRevision: uint64(b.Version + 1), ConfigRevision: uint64(config)},
		Meta{Thread: thread, Round: b.Round, Position: b.Version + 1, Battle: b.No, Day: day}, time.Now().Add(6*time.Hour))
}

func (g *Game) battleInput(ctx context.Context, tx pgx.Tx, r *Run) (*domain.Round, error) {
	var day string
	var raw []byte
	if err := tx.QueryRow(ctx, `select day::text,revisions from frozen where id=$1`, r.Job.InputId).Scan(&day, &raw); err != nil {
		return nil, err
	}
	var revs []struct {
		Msg, Rev int64
		Side     string
	}
	if err := json.Unmarshal(raw, &revs); err != nil {
		return nil, err
	}
	b, err := g.battle(ctx, tx, r.Meta.Thread)
	if err != nil {
		return nil, err
	}
	out := &domain.Round{PartyA: b.PartyA, PartyB: b.PartyB, A: []domain.Source{}, B: []domain.Source{}, Unknown: []domain.Source{}}
	pools := map[string]*domain.Pool{}
	for _, v := range revs {
		var body, side string
		var msgId, revNo, author int64
		err := tx.QueryRow(ctx, `select body,side,msg_id,rev,author_id from battle_input where game_id=1 and thread_id=$1 and round_no=$2 and msg_id=$3 and rev=$4 order by part_no limit 1`, r.Meta.Thread, r.Meta.Round, v.Msg, v.Rev).Scan(&body, &side, &msgId, &revNo, &author)
		if err != nil {
			continue
		}
		s := domain.Source{ID: ref(msgId, revNo), Text: body, Date: day}
		switch side {
		case "A":
			out.A = append(out.A, s)
		case "B":
			out.B = append(out.B, s)
		case "admin":
			out.Overrides = append(out.Overrides, s)
		default:
			out.Unknown = append(out.Unknown, s)
		}
		for _, pool := range g.parsePools(side, body) {
			if old := pools[pool.ID]; old != nil {
				if pool.Max != nil && (old.Max == nil || *pool.Max > *old.Max) {
					old.Max = pool.Max
				}
				continue
			}
			pools[pool.ID] = &pool
		}
	}
	rows, err := tx.Query(ctx, `select body from restricted_note where game_id=1 and not disabled and arbiter
		and start_day<=$1::date and (end_day is null or end_day>=$1::date)
		and (parties && $2::text[]) order by start_day,id,rev`, day, []string{b.PartyA, b.PartyB})
	if err == nil {
		i := 0
		for rows.Next() {
			var body string
			if rows.Scan(&body) == nil {
				i++
				out.Overrides = append(out.Overrides, domain.Source{ID: fmt.Sprintf("N%d", i), Text: body, Date: day})
			}
		}
		rows.Close()
	}
	for _, p := range pools {
		out.Pools = append(out.Pools, *p)
	}
	sort.Slice(out.Pools, func(i, j int) bool { return out.Pools[i].ID < out.Pools[j].ID })
	return out, nil
}

var numberRE = regexp.MustCompile(`(\d{1,7})\s*(человек|людей|бойц|солдат|машин|самолёт|самолет|танк)`)
var unitRE = regexp.MustCompile(`(?i)\b(unit\d+|airgroup\d+|[A-Z]\d+)\b`)
var groupRE = regexp.MustCompile(`(?i)(?:групп[аы]?|отряд|сторон[аы]?)\s+([A-Z]\d+)\b`)

// parsePools extracts a stable pool per side, unit token and unit kind.
// Place IDs such as R7 or G are never mistaken for unit names.
func (g *Game) parsePools(side, text string) []domain.Pool {
	if side != "A" && side != "B" {
		return nil
	}
	places := map[string]bool{}
	for _, p := range g.Scenario.Places {
		places[strings.ToLower(p.ID)] = true
	}
	unit := ""
	if m := groupRE.FindStringSubmatch(text); len(m) == 2 {
		unit = m[1]
	}
	if unit == "" {
		for _, candidate := range unitRE.FindAllString(text, -1) {
			if !places[strings.ToLower(candidate)] {
				unit = candidate
				break
			}
		}
	}
	if unit == "" {
		unit = strings.ToUpper(side) + "-force"
	}
	unit = strings.ToUpper(unit)
	var pools []domain.Pool
	for _, m := range numberRE.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[1])
		unitName := "people"
		switch m[2] {
		case "машин", "самолёт", "самолет", "танк":
			unitName = "vehicles"
		}
		id := strings.ToUpper(side) + "-" + unit + "-" + unitName
		max := n
		pools = append(pools, domain.Pool{ID: id, Side: side, Unit: unitName, Max: &max})
	}
	return pools
}

func (g *Game) closeRound(ctx context.Context, thread int64) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `update battle set status='closed',closed_at=now() where game_id=1 and thread_id=$1 and status='open'`, thread)
		if err == nil && tag.RowsAffected() > 0 {
			metrics.BattleRounds.WithLabelValues("closed").Inc()
			audit.Battle(0, 0, thread, "closed", "closed", "", "", 0)
		}
		return err
	})
}

func (g *Game) nextRound(ctx context.Context, thread int64) (*battleRow, error) {
	var out *battleRow
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		b, err := g.battle(ctx, tx, thread)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version)
			values(1,$1,$2,$3,nullif($4,''),nullif($5,''),'open',0)`, thread, b.Round+1, b.No, b.PartyA, b.PartyB); err != nil {
			return err
		}
		out, err = g.battle(ctx, tx, thread)
		if err == nil && out != nil {
			metrics.BattleRounds.WithLabelValues("opened").Inc()
			audit.Battle(out.No, out.Round, thread, "opened", "open", out.PartyA, out.PartyB, 0)
		}
		return err
	})
	return out, err
}
