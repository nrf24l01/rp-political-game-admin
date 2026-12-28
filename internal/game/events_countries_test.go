//go:build integration

package game

import (
	"context"
	"testing"

	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// A host event touching several countries gets one binding per country (no
// code gluing), and the events filter matches any of them in a multi-select.
func TestAddEventMultiCountryAndFilter(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	_, err = g.AddEvent(ctx, web.AddEventRequest{
		Countries: []string{"DE", "PL"},
		Text:      "Германия и Польша подписали договор.",
		Source:    "проверка",
	})
	testkit.Must(t, err)
	var msgID int64
	testkit.Must(t, db.QueryRow(ctx, `select msg_id from pub_revision where origin='admin' limit 1`).Scan(&msgID))
	var codes string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(string_agg(code, ',' order by code),'') from post_country where msg_id=$1`, msgID).Scan(&codes))
	if codes != "DE,PL" {
		t.Fatalf("bindings wrong: %q", codes)
	}
	var stored string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(country,'') from pub_revision where msg_id=$1`, msgID).Scan(&stored))
	if stored != "" {
		t.Fatalf("codes glued into country: %q", stored)
	}

	// Multi-select filter matches the affected bindings.
	out, err := g.Events(ctx, web.EventFilter{Countries: []string{"PL"}})
	testkit.Must(t, err)
	rows := out.(map[string]any)["events"].([]web.EventRow)
	if len(rows) != 1 || rows[0].Affected != "DE,PL" {
		t.Fatalf("filter wrong: %+v", rows)
	}
	out, err = g.Events(ctx, web.EventFilter{Countries: []string{"IR"}})
	testkit.Must(t, err)
	if rows = out.(map[string]any)["events"].([]web.EventRow); len(rows) != 0 {
		t.Fatalf("unrelated filter matched: %+v", rows)
	}
}
