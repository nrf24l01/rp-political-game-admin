// Read-only web view of the war conflicts: the list mirrors what the host
// sees in Telegram (parties, round, last calculation, the final result), the
// detail shows the round inputs, the pinned frozen snapshot and the last
// calculation answer. Nothing here mutates: binding, freezing, calculating
// and finishing stay Telegram actions.
package postgres

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

// WarListRow is one conflict of the wars screen.
type WarListRow struct {
	Thread         int64
	Title          string
	No, Round      int64
	PartyA, PartyB string
	Status         string
	// CalcDay is the pinned day of the latest frozen snapshot; empty when
	// the conflict was never calculated.
	CalcDay string
	// CalcStatus: "running" while a battle job of the latest snapshot is in
	// flight, "ready" when an ok model answer exists, "" when never run.
	CalcStatus string
	// ResultBody is the final result event (a negative synthetic message)
	// of a closed conflict; empty while the war is open.
	ResultBody string
}

// WarsList lists every conflict topic with its newest round.
func (r *Repo) WarsList(ctx context.Context, tx pgx.Tx) ([]WarListRow, error) {
	rows, err := tx.Query(ctx, `with lb as (
			select distinct on (thread_id) thread_id, round_no, battle_no,
				coalesce(party_a,'') party_a, coalesce(party_b,'') party_b, status
			from battle where game_id=1 order by thread_id, round_no desc)
		select lb.thread_id, coalesce(tn.title,''), lb.battle_no, lb.round_no,
			lb.party_a, lb.party_b, lb.status,
			coalesce(f.day::text,''), coalesce(f.id::text,'')
		from lb
		left join thread_name tn on tn.thread_id=lb.thread_id
		left join lateral (select fr.day, fr.id from frozen fr where fr.thread_id=lb.thread_id
			order by fr.round_no desc, fr.day desc limit 1) f on true
		order by lb.status, lb.thread_id`)
	if err != nil {
		return nil, err
	}
	type frozen struct {
		id  string
		day string
	}
	fr := map[int64]frozen{}
	var out []WarListRow
	for rows.Next() {
		var w WarListRow
		var f frozen
		if err := rows.Scan(&w.Thread, &w.Title, &w.No, &w.Round, &w.PartyA, &w.PartyB,
			&w.Status, &f.day, &f.id); err != nil {
			return nil, err
		}
		w.CalcDay = f.day
		fr[w.Thread] = f
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		w := &out[i]
		if w.ResultBody, err = r.WarResultBody(ctx, tx, w.Thread); err != nil {
			return nil, err
		}
		if w.CalcStatus, err = r.battleCalcStatus(ctx, tx, fr[w.Thread].id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// battleCalcStatus resolves the state of the last calculation of one frozen
// snapshot: a battle job in flight wins, an ok model answer marks ready.
func (r *Repo) battleCalcStatus(ctx context.Context, tx pgx.Tx, frozenID string) (string, error) {
	if frozenID == "" {
		return "", nil
	}
	var running, ready bool
	err := tx.QueryRow(ctx, `select
			exists(select 1 from job j where j.kind='battle' and j.input_id=$1
				and j.status in ('pending','active','sending')),
			exists(select 1 from llm_call c join job j on j.id::text=c.trace_id
				where j.kind='battle' and j.input_id=$1 and c.stage='battle' and c.status='ok')`,
		frozenID).Scan(&running, &ready)
	if err != nil || running {
		return "running", err
	}
	if ready {
		return "ready", nil
	}
	return "", nil
}

// WarResultBody returns the latest active revision of the final result event
// (a negative synthetic message) of one conflict; empty while absent.
func (r *Repo) WarResultBody(ctx context.Context, tx pgx.Tx, thread int64) (string, error) {
	var body string
	err := tx.QueryRow(ctx, `select p.body from pub_revision p
		where p.game_id=1 and p.msg_id in (select msg_id from war_post where thread_id=$1 and msg_id<0)
			and p.rev=(select max(rev) from pub_revision r2 where r2.game_id=p.game_id and r2.msg_id=p.msg_id)
			and not p.voided limit 1`, thread).Scan(&body)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return body, nil
}

// WarInput is one заявка of a round as the wars detail shows it.
type WarInput struct {
	Side string
	Body string
	Day  string
	Msg  int64
	Rev  int64
	Part int
}

// WarDetail is the expanded view of one conflict.
type WarDetail struct {
	Thread         int64
	Title          string
	No, Round      int64
	PartyA, PartyB string
	Status         string
	GameDay        string
	CalcDay        string
	CalcStatus     string
	// Inputs lists the round's live заявки; Frozen the pinned snapshot ones
	// when a calculation snapshot exists.
	Inputs []WarInput
	Frozen []WarInput
	// Calc is the parsed answer of the latest ok battle attempt; nil when
	// there is none or it is not valid JSON — Raw carries the stored text.
	Calc    map[string]any
	RawCalc string
	// ResultBody is the final result event of a closed conflict.
	ResultBody string
}

// WarDetail returns the read-only detail of one conflict topic; a topic
// without any battle row (never calculated) still lists its inputs.
func (r *Repo) WarDetail(ctx context.Context, tx pgx.Tx, thread int64) (*WarDetail, error) {
	d := &WarDetail{Thread: thread}
	err := tx.QueryRow(ctx, `select coalesce(tn.title,''),
			b.battle_no, b.round_no, coalesce(b.party_a,''), coalesce(b.party_b,''), b.status
		from (select distinct on (thread_id) thread_id, round_no, battle_no,
				coalesce(party_a,'') party_a, coalesce(party_b,'') party_b, status
			from battle where game_id=1 and thread_id=$1 order by thread_id, round_no desc) b
		left join thread_name tn on tn.thread_id=b.thread_id`, thread).
		Scan(&d.Title, &d.No, &d.Round, &d.PartyA, &d.PartyB, &d.Status)
	if err == pgx.ErrNoRows {
		// A bound topic without a calculation: title and inputs only.
		d.Status = "open"
		if err := tx.QueryRow(ctx, `select coalesce(title,'') from thread_name where thread_id=$1`, thread).
			Scan(&d.Title); err != nil && err != pgx.ErrNoRows {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if d.GameDay, err = r.GameDay(ctx, tx); err != nil {
		return nil, err
	}
	// Live заявки of the newest round, voided posts excluded.
	if d.Round > 0 {
		parts, err := r.BattleInputSnapshot(ctx, tx, thread, d.Round, d.GameDay)
		if err != nil {
			return nil, err
		}
		d.Inputs = make([]WarInput, 0, len(parts))
		for _, p := range parts {
			d.Inputs = append(d.Inputs, WarInput{Side: p.Side, Body: p.Body,
				Day: p.Day, Msg: p.Msg, Rev: p.Rev, Part: p.Part})
		}
	}
	// The pinned snapshot of the last calculation, when one exists.
	var fid string
	var revBlob []byte
	err = tx.QueryRow(ctx, `select id::text, day::text, revisions from frozen
		where thread_id=$1 order by round_no desc, day desc limit 1`, thread).
		Scan(&fid, &d.CalcDay, &revBlob)
	switch {
	case err == pgx.ErrNoRows:
	case err != nil:
		return nil, err
	default:
		_ = revBlob
		if d.CalcStatus, err = r.battleCalcStatus(ctx, tx, fid); err != nil {
			return nil, err
		}
		if d.Frozen, err = r.frozenInputs(ctx, tx, fid); err != nil {
			return nil, err
		}
		if d.RawCalc, err = r.battleAnswer(ctx, tx, fid); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(d.RawCalc), &d.Calc) != nil {
			d.Calc = nil
		}
	}
	if d.ResultBody, err = r.WarResultBody(ctx, tx, thread); err != nil {
		return nil, err
	}
	return d, nil
}

// frozenInputs unpacks the pinned round sources of one snapshot.
func (r *Repo) frozenInputs(ctx context.Context, tx pgx.Tx, id string) ([]WarInput, error) {
	var blob []byte
	if err := tx.QueryRow(ctx, `select revisions from frozen where id=$1`, id).Scan(&blob); err != nil {
		return nil, err
	}
	var snap struct {
		Round struct {
			A         []domainSource `json:"A"`
			B         []domainSource `json:"B"`
			Unknown   []domainSource `json:"Unknown"`
			Overrides []domainSource `json:"Overrides"`
		} `json:"round"`
	}
	if json.Unmarshal(blob, &snap) != nil {
		return []WarInput{}, nil
	}
	out := []WarInput{}
	add := func(side string, srcs []domainSource) {
		for _, s := range srcs {
			out = append(out, WarInput{Side: side, Body: s.Text, Day: s.Date})
		}
	}
	add("A", snap.Round.A)
	add("B", snap.Round.B)
	add("admin", snap.Round.Overrides)
	add("unknown", snap.Round.Unknown)
	return out, nil
}

// domainSource mirrors the JSON shape of a pinned round source.
type domainSource struct {
	ID   string `json:"ID"`
	Text string `json:"Text"`
	Date string `json:"Date"`
}

// battleAnswer returns the raw content of the latest ok battle attempt of
// one frozen snapshot; empty when none is stored.
func (r *Repo) battleAnswer(ctx context.Context, tx pgx.Tx, frozenID string) (string, error) {
	var body string
	err := tx.QueryRow(ctx, `select coalesce(c.response_body,'') from llm_call c
		join job j on j.id::text=c.trace_id
		where j.kind='battle' and j.input_id=$1 and c.stage='battle' and c.status='ok'
		order by c.started_at desc limit 1`, frozenID).Scan(&body)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return body, nil
}
