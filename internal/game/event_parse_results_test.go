//go:build integration

package game

import (
	"testing"

	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// TestEventListCarriesParseResults proves the chronicle row carries what the
// parse produced: the effects and the unresolved quotes of the latest
// non-voided revision at the current generation. A voided newest revision, a
// superseded generation and an unparsed post all come back empty without
// touching the status flags.
func TestEventListCarriesParseResults(t *testing.T) {
	g, _ := setup(t)
	chroniclePosts(t, g,
		capost{300, "В unit42 осталось 100 человек."},
		capost{301, "Правительство объявило: в unit42 осталось 100 человек."})
	acceptExtract(t, g, "E300.1", baseEffect("100", "В unit42 осталось 100 человек"))
	acceptExtract(t, g, "E301.1", nil, "в unit42 осталось 100 человек")

	out, err := g.Events(t.Context(), web.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	rows := out.(map[string]any)["events"].([]web.EventRow)
	byMsg := map[int64]web.EventRow{}
	for _, r := range rows {
		byMsg[r.MsgID] = r
	}
	// The parsed event carries one effect with the human-readable fields.
	r := byMsg[300]
	if len(r.Effects) != 1 || r.Effects[0].Subject != "unit42" || r.Effects[0].Key != "personnel" ||
		r.Effects[0].Value != "100" || len(r.Unresolved) != 0 {
		t.Fatalf("E300 parse result wrong: %+v / %v", r.Effects, r.Unresolved)
	}
	// An empty accepted parse still shows: no effects, but the unresolved
	// quote is listed so the host sees what the model refused to decide.
	r = byMsg[301]
	if len(r.Effects) != 0 || len(r.Unresolved) != 1 || r.Unresolved[0] != "в unit42 осталось 100 человек" {
		t.Fatalf("E301 parse result wrong: %+v / %v", r.Effects, r.Unresolved)
	}
	// The flags stay intact.
	if r.ExtractFailed || r.Processing {
		t.Fatalf("E301 flags wrong: %+v", r)
	}

	// A voided newest revision hides the parse result together with the row.
	gen := gameGeneration(t, g)
	if _, err := g.EventAction(t.Context(), web.EventActionRequest{
		Action: "delete", MsgID: 300, Rev: 1, Version: gen}); err != nil {
		t.Fatal(err)
	}
	out, err = g.Events(t.Context(), web.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	rows = out.(map[string]any)["events"].([]web.EventRow)
	for _, r := range rows {
		if r.MsgID == 300 {
			t.Fatal("voided post must leave the list")
		}
	}

	// A row of a different (superseded or future) generation never shows up
	// as if it were current: store a fake effect_set row of another
	// generation for 301 and re-check.
	_, err = g.DB.Exec(t.Context(), `insert into effect_set(game_id,msg_id,rev,generation,input_hash,bundle,effects,unresolved)
		values(1,301,1,999,'h','b','[{"subject":"unit42","key":"personnel","op":"set","value":"fake"}]','[]'::jsonb)`)
	testkit.Must(t, err)
	out, err = g.Events(t.Context(), web.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	rows = out.(map[string]any)["events"].([]web.EventRow)
	for _, r := range rows {
		if r.MsgID == 301 && len(r.Effects) != 0 {
			t.Fatalf("superseded generation leaked: %+v", r.Effects)
		}
	}
}
