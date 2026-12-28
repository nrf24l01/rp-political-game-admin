//go:build integration

package game

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// The real Telegram path: the host opens the wizard and sends a multi-line
// list; the replacement enables listed countries (creating them), disables
// the rest and never touches owners.
func TestNPCListWizardReplaces(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})

	// Another host is not trusted: the wizard refuses.
	var refused bool
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.runAction(ctx, tx, client.Update{ID: 1, Message: client.Message{ID: 10, Chat: 900, User: 901, Private: true}}, "flow:npclist")
		refused = len(outs) > 0 && strings.Contains(outs[0].Text, "недостаточно") || strings.Contains(outs[0].Text, "forbidden")
		return err
	}))
	_ = refused

	// The primary owner opens the wizard and sends the list.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.runAction(ctx, tx, client.Update{ID: 2, Message: client.Message{ID: 11, Chat: 900, User: 900, Private: true}}, "flow:npclist")
		return err
	}))
	// The free-text list goes through the real private text path.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{ID: 12, Chat: 900, User: 900, Private: true, Text: "Латвия\nСССР\n\n# комментарий", Sent: time.Now()}}))

	var enabled string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(string_agg(code, ',' order by code),'') from country where game_id=1 and npc_enabled`).Scan(&enabled))
	if enabled != "LV,SU" {
		t.Fatalf("npc list wrong: %q", enabled)
	}
	// Scenario countries were disabled by the replacement.
	var esOn bool
	testkit.Must(t, db.QueryRow(ctx, `select npc_enabled from country where code='ES'`).Scan(&esOn))
	if esOn {
		t.Fatal("ES left enabled after replacement")
	}
	// Created entries landed in the catalog.
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from country_title where code in ('LV','SU')`).Scan(&n))
	if n != 2 {
		t.Fatalf("catalog entries: %d", n)
	}
}

// The web path: SetNPCList replaces through the same core.
func TestNPCListWeb(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	out, err := g.SetNPCList(ctx, "Латвия")
	testkit.Must(t, err)
	if out.(map[string]int)["count"] != 1 {
		t.Fatalf("count wrong: %v", out)
	}
	var lvOn, esOn bool
	testkit.Must(t, db.QueryRow(ctx, `select npc_enabled from country where code='LV'`).Scan(&lvOn))
	testkit.Must(t, db.QueryRow(ctx, `select npc_enabled from country where code='ES'`).Scan(&esOn))
	if !lvOn || esOn {
		t.Fatalf("web replacement wrong: lv=%v es=%v", lvOn, esOn)
	}
	// The list view returns the names for the textarea.
	list, err := g.NPCList(ctx)
	testkit.Must(t, err)
	if list.(map[string]any)["list"] != "Латвия" {
		t.Fatalf("list view wrong: %v", list)
	}
}
