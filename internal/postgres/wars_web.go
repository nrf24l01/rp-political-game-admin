// Read-only web view of the war conflicts: the list mirrors what the host
// sees in Telegram (parties, round, last calculation, the final result), the
// detail shows the round inputs, the pinned frozen snapshot and the last
// calculation answer. Nothing here mutates: binding, freezing, calculating
// and finishing stay Telegram actions.
package postgres

import (
	"context"
	"encoding/json"
	"strings"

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
	var out []WarListRow
	for rows.Next() {
		var w WarListRow
		var day, fid string
		if err := rows.Scan(&w.Thread, &w.Title, &w.No, &w.Round, &w.PartyA, &w.PartyB,
			&w.Status, &day, &fid); err != nil {
			return nil, err
		}
		w.CalcDay = day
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
		if w.CalcStatus, err = r.battleCalcStatus(ctx, tx, w.Thread); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// battleCalcStatus resolves the state of the last calculation of one
// conflict. The last attempt is the newest battle job of the thread's
// snapshots by created_at — never by the model call time. A job in flight
// reports running; a finished job reports done even when no llm_call trace
// survives; an ok battle trace still reports ready for the UI emphasis.
func (r *Repo) battleCalcStatus(ctx context.Context, tx pgx.Tx, thread int64) (string, error) {
	var status string
	err := tx.QueryRow(ctx, `select case
			when j.status in ('pending','active','sending') then 'running'
			when exists (select 1 from llm_call c where c.trace_id=j.id::text
				and c.stage='battle' and c.status='ok') then 'ready'
			when j.status='done' then 'done'
			else '' end
		from job j
		where j.kind='battle' and j.input_id in (
				select id::text from frozen where thread_id=$1)
		order by j.created_at desc limit 1`, thread).Scan(&status)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return status, nil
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

// WarInput is one event of a conflict as the wars detail shows it: the
// stored input row with the author country and the parse result of the
// current revision.
type WarInput struct {
	Side string
	Body string
	Day  string
	Msg  int64
	Rev  int64
	Part int
	// Round is the conflict round the input belongs to.
	Round int64
	// Country is the author country of the stored revision; empty for a
	// legacy input without any pub_revision.
	Country string
	// Effects and Unresolved are the raw parse-result JSON of the current
	// revision; empty when the event was never parsed.
	Effects    []byte
	Unresolved []byte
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
	// The war's events: every active battle_input of the conflict — legacy
	// rows without a pub_revision included, deleted (voided) excluded —
	// with the author country and the parse result of the current revision.
	// The side label comes from the stored input side, which follows the
	// author's country at intake: the affected (target) countries never
	// flip it. The calculation passes the same rows, undated ones without
	// a day — no fictitious date is substituted anywhere.
	if parts, err := r.WarEvents(ctx, tx, thread); err != nil {
		return nil, err
	} else if len(parts) > 0 {
		d.Inputs = parts
	}
	// The pinned snapshot of the last calculation, when one exists. The
	// date is kept for legacy compatibility but the panel no longer shows
	// it: the calculation itself has no day.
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
		if d.CalcStatus, err = r.battleCalcStatus(ctx, tx, thread); err != nil {
			return nil, err
		}
		if d.Frozen, err = r.frozenInputs(ctx, tx, fid); err != nil {
			return nil, err
		}
		if d.RawCalc, err = r.battleAnswer(ctx, tx, thread); err != nil {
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

// WarEvents lists the conflict's events: every active battle_input row with
// the latest revision per message across all rounds — legacy rows without a
// pub_revision included, deleted (voided) inputs excluded — joined with the
// author country and the parse result of that revision at the current
// generation. This is the same composition the calculation receives, shown
// on the screen: author sides, no day filtering, no substituted dates.
func (r *Repo) WarEvents(ctx context.Context, tx pgx.Tx, thread int64) ([]WarInput, error) {
	rows, err := tx.Query(ctx, `select bi.round_no, bi.msg_id, bi.rev, bi.part_no, bi.side, bi.body,
			coalesce(pr.game_day::text, ''), coalesce(pr.country, ''),
			coalesce(es.effects, '[]'::jsonb), coalesce(es.unresolved, '[]'::jsonb)
		from battle_input bi
		left join pub_revision pr on pr.game_id=1 and pr.msg_id=bi.msg_id and pr.rev=bi.rev
		left join lateral (select e.effects, e.unresolved from effect_set e
			where e.game_id=1 and e.msg_id=bi.msg_id and e.rev=bi.rev
			order by e.generation desc limit 1) es on true
		where bi.game_id=1 and bi.thread_id=$1
		  and bi.rev=(select max(bi2.rev) from battle_input bi2
			where bi2.game_id=1 and bi2.thread_id=$1 and bi2.msg_id=bi.msg_id)
		  and not exists (select 1 from pub_revision pv where pv.game_id=bi.game_id
			and pv.msg_id=bi.msg_id and pv.rev>=bi.rev and pv.voided)
		order by bi.round_no, bi.msg_id, bi.part_no`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WarInput{}
	for rows.Next() {
		var v WarInput
		if err := rows.Scan(&v.Round, &v.Msg, &v.Rev, &v.Part, &v.Side, &v.Body,
			&v.Day, &v.Country, &v.Effects, &v.Unresolved); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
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

// battleAnswer returns the content of the latest battle attempt of one
// conflict, newest job first by created_at. The provider answer may travel
// as the raw envelope with choices[].message.content — the content is
// unwrapped; a stored plain draft passes through as is. Only an ok trace
// carries an answer; empty when none is stored.
func (r *Repo) battleAnswer(ctx context.Context, tx pgx.Tx, thread int64) (string, error) {
	var body string
	err := tx.QueryRow(ctx, `select coalesce(c.response_body,'') from llm_call c
		join job j on j.id::text=c.trace_id
		where j.kind='battle' and c.stage='battle' and c.status='ok'
			and j.input_id in (select id::text from frozen where thread_id=$1)
		order by j.created_at desc, c.started_at desc limit 1`, thread).Scan(&body)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return providerContent(body), nil
}

// providerContent unwraps the provider envelope: an answer shaped as
// {"choices":[{"message":{"content":"..."}}]} yields the content; anything
// else — a stored accepted draft — passes through unchanged.
func providerContent(raw string) string {
	if !strings.HasPrefix(raw, "{") {
		return raw
	}
	var env struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(raw), &env) != nil || len(env.Choices) == 0 || env.Choices[0].Message.Content == "" {
		return raw
	}
	return env.Choices[0].Message.Content
}
