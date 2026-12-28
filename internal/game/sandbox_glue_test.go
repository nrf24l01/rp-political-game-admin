//go:build integration

package game

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

func respondSandbox(t *testing.T, b *bus.Bus, captured *domain.Input) {
	t.Helper()
	sub, err := b.NC.Subscribe(bus.SandboxSubject, func(m *nats.Msg) {
		var req bus.SandboxBattleRequest
		if json.Unmarshal(m.Data, &req) != nil {
			t.Error("bad sandbox request payload")
			return
		}
		var in domain.Input
		if err := json.Unmarshal(req.Input, &in); err != nil {
			t.Errorf("bad input json: %v", err)
			return
		}
		*captured = in
		cost := 0.01
		reply, _ := json.Marshal(bus.SandboxBattleReply{OK: true, Result: []byte(
			`{"outcome":"A","summary":"Сторона A победила.","sides":[]}`), Cost: &cost})
		_ = m.Respond(reply)
	})
	testkit.Must(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
}

// Without «use current day» only the two briefs travel: no state, no scenario
// demo facts, no pools; the parties are canonical codes with friendly names
// in the catalog (СССР→SU, СССР/USSR/USA → dictionary codes).
func TestSandboxBriefsOnly(t *testing.T) {
	g, b := setup(t)
	ctx := t.Context()
	var captured domain.Input
	respondSandbox(t, b, &captured)

	out, err := g.SandboxBattle(ctx, webSandboxReq("СССР", "USA", false))
	testkit.Must(t, err)
	if out.Error != "" || len(out.Result) == 0 {
		t.Fatalf("unexpected reply: %+v", out)
	}
	in := captured
	if in.Round == nil || in.Round.PartyA != "SU" || in.Round.PartyB != "US" {
		t.Fatalf("parties must be canonical codes, got %+v", in.Round)
	}
	if len(in.Round.Pools) != 0 {
		t.Fatalf("pools must never travel from the sandbox: %+v", in.Round.Pools)
	}
	if len(in.State) != 0 {
		t.Fatalf("without the flag no state travels: %+v", in.State)
	}
	if _, demo := in.Entities["SC"]; demo {
		t.Fatalf("scenario demo entities must not travel: %v", in.Entities)
	}
	if len(in.Places) != 0 {
		t.Fatalf("scenario geography must not travel: %+v", in.Places)
	}
	if len(in.Evidence) != 2 || in.Evidence[0].Country != "SU" || in.Evidence[1].Country != "US" {
		t.Fatalf("evidence must be the two briefs: %+v", in.Evidence)
	}
	// Friendly names ride with the codes for the model.
	if !contains(in.Entities["SU"], "Советский Союз") && !contains(in.Entities["SU"], "СССР") {
		t.Fatalf("friendly name missing for SU: %v", in.Entities["SU"])
	}
}

// With the flag only the two parties' public context from the snapshot
// travels: their facts valid on the day, related reports (still marked
// «report») and nothing foreign, hidden or demo.
func TestSandboxCurrentDayOnlyPartyContext(t *testing.T) {
	g, b := setup(t)
	ctx := t.Context()
	var captured domain.Input
	respondSandbox(t, b, &captured)

	world := domain.World{
		Facts: []domain.Fact{
			{Subject: "SU.ARMY", Key: "personnel", Value: "120000", Since: "1936-06-01", Status: "known"},
			{Subject: "US.NAVY", Key: "readiness", Value: "высокая", Since: "1936-06-01", Status: "known"},
			{Subject: "PL.ARMY", Key: "personnel", Value: "300000", Since: "1936-06-01", Status: "known"},
			{Subject: "SC.R7", Key: "control", Value: "B", Since: "1936-06-01", Status: "known"},
			{Subject: "SC.G", Key: "state", Value: "intact", Since: "1936-06-01", Status: "known"},
			// A demo place even under the party code stays out.
			{Subject: "SC.GB", Key: "control", Value: "SU", Since: "1936-06-01", Status: "known"},
			// The training scenario marks demo facts by Ref while the
			// subject itself is real: filtered by Ref for training-1936-v1.
			{Subject: "GB.cabinet", Key: "policy", Value: "перевооружение", Since: "1936-06-01", Ref: "SC.GB", Status: "known"},
			// A real extracted effect of the party travels with its E-ref.
			{Subject: "SU.ARMY", Key: "personnel", Value: "125000", Since: "1936-06-02", Ref: "E90.1", Status: "known"},
			{Subject: "SU.OLD", Key: "personnel", Value: "100000", Since: "1936-05-01", Until: "1936-06-01", Status: "known"},
			// A place controlled by SU: the control fact plus the related
			// object data travel even though the subject is not party-owned.
			{Subject: "R7", Key: "control", Value: "SU", Since: "1936-06-01", Status: "known"},
			{Subject: "R7", Key: "defense", Value: "укреплён", Since: "1936-06-01", Status: "known"},
		},
		Reports: []domain.Fact{
			{Subject: "SU.ARMY", Key: "personnel", Value: "150000", Since: "1936-06-01", Status: "report"},
			{Subject: "SU.ARMY", Key: "personnel", Value: "9", Since: "1936-06-10", Status: "report"},
			{Subject: "SU.ARMY", Key: "personnel", Value: "7", Since: "1936-06-01", Until: "1936-06-02", Status: "report"},
			{Subject: "PL.ARMY", Key: "personnel", Value: "9", Since: "1936-06-01", Status: "report"},
		},
	}
	facts, err := json.Marshal(world)
	testkit.Must(t, err)
	day := "1936-06-03"
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		head, _, _, err := g.repo.Revisions(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into snapshot(game_id,seq,game_day,facts,plans,source_map)
			values(1,$1,$2,$3,'[]','{}') on conflict (game_id,seq) do update set facts=excluded.facts`,
			head, day, facts); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update game set game_day=$1 where id=1`, day)
		return err
	}))

	out, err := g.SandboxBattle(ctx, webSandboxReq("USSR", "Америка", true))
	testkit.Must(t, err)
	if out.Error != "" || len(out.Result) == 0 {
		t.Fatalf("unexpected reply: %+v", out)
	}
	in := captured
	if in.Date != day {
		t.Fatalf("sandbox must run on the game day %s, got %s", day, in.Date)
	}
	if in.Round.PartyA != "SU" || in.Round.PartyB != "US" {
		t.Fatalf("USSR/Америка must resolve to SU/US, got %s/%s", in.Round.PartyA, in.Round.PartyB)
	}
	subjects := map[string]bool{}
	for _, f := range in.State {
		subjects[f.Subject+"|"+f.Key+"|"+f.Value] = true
		if f.Status == "report" && f.Since != "1936-06-01" {
			t.Fatalf("only reports of the day travel: %+v", f)
		}
	}
	for _, want := range []string{
		"SU.ARMY|personnel|120000", "US.NAVY|readiness|высокая",
		"SU.ARMY|personnel|150000", "R7|control|SU", "R7|defense|укреплён",
		"SU.ARMY|personnel|125000",
	} {
		if !subjects[want] {
			t.Fatalf("missing party fact/report %s in %+v", want, in.State)
		}
	}
	for _, s := range []string{"PL.ARMY", "SC.R7", "SC.G", "SC.GB", "SU.OLD", "GB.cabinet"} {
		for k := range subjects {
			if len(k) >= len(s) && k[:len(s)] == s {
				t.Fatalf("foreign/demo subject %s leaked into sandbox: %+v", s, in.State)
			}
		}
	}
	// Reports stay unconfirmed even inside the state.
	for _, f := range in.State {
		if f.Value == "150000" && f.Status != "report" {
			t.Fatalf("report lost its status: %+v", f)
		}
	}
}

func webSandboxReq(partyA, partyB string, useDay bool) web.SandboxBattleRequest {
	return web.SandboxBattleRequest{PartyA: partyA, PartyB: partyB, BriefA: "вводные A", BriefB: "вводные B", UseCurrentDay: useDay}
}
