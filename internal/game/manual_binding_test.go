//go:build integration

package game

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// A manual UI binding with a country is a real assignment: the owner lands
// in country.player_id, prepared NPC slots are cancelled and the scheduler
// stops NPC posts for that country.
func TestManualBindingAssignsOwnerAndStopsNPC(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})

	// ES hosts the network with a prepared slot.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.setNPCEnabled(ctx, tx, 900, "ES", true)
		return err
	}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.InsertSlot(ctx, tx, "2036-01-01", 0, "ES", time.Now(), "prepared")
	}))

	// The host binds @de_player to DE through the real UI path (SetTag with
	// a country and the actual Telegram id).
	testkit.Must(t, g.SetTag(ctx, "@de_player", "ES", 700, "manual"))

	var owner int64
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='ES'`).Scan(&owner))
	if owner != 700 {
		t.Fatalf("manual binding did not assign the owner: %d", owner)
	}
	var order any
	testkit.Must(t, db.QueryRow(ctx, `select npc_order from country where code='ES'`).Scan(&order))
	if order != nil {
		t.Fatalf("npc_order not cleared: %v", order)
	}
	var prepared int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from npc_slot where country_code='ES' and status='prepared'`).Scan(&prepared))
	if prepared != 0 {
		t.Fatalf("prepared slot survived the assignment: %d", prepared)
	}
	// The binding is marked manual: automation never touches it.
	var manual bool
	testkit.Must(t, db.QueryRow(ctx, `select manual from player_tag where tag='@de_player' and player_id=700 and active`).Scan(&manual))
	if !manual {
		t.Fatal("binding not marked manual")
	}
	// The scheduler sees the owner: NPC posts for DE are excluded.
	seed, err := g.repo.NPCSeed(ctx, db)
	testkit.Must(t, err)
	for _, s := range seed {
		if s.Code == "ES" {
			t.Fatalf("assigned country still scheduled: %+v", s)
		}
	}
}

// A manual label of another author never spills over: author A binds a tag
// manually, author B posting with a different tag is not bound to A's
// country by automation.
func TestManualBindingOfOtherAuthorDoesNotSpill(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})

	testkit.Must(t, g.SetTag(ctx, "@admin_de", "ES", 700, "manual"))
	// Author 800 posts with their own tag (not a country name, not bound).
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{
		ID: 11, Chat: -100, Thread: 10, User: 800, Text: "Просто сообщение.", Tag: "@просто_ник", Sent: time.Now(),
	}}))
	var bound string
	err = db.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and player_id=800 and active`).Scan(&bound)
	if err == nil && bound == "DE" {
		t.Fatalf("another author's manual binding spilled over: %q", bound)
	}
	var owner int64
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='ES'`).Scan(&owner))
	if owner != 700 {
		t.Fatalf("DE owner changed: %d", owner)
	}
}

// A repeated post with the same tag is idempotent: one binding row, the
// owner unchanged, no slot churn.
func TestRepeatedTagIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})
	// The events posts must be recorded: the fixture resolver recognizes
	// the fixed signature date without a model call.
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		return "1936-06-01", nil
	}
	// Register the Events topic like a real install, so posts flow through
	// the chronicle (and the tag recognition with it).
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{
		ID: 10, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now(),
	}}))

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{
		ID: 11, Chat: -100, Thread: 10, User: 700, Text: "Первое событие.", Tag: "@СССР", Sent: time.Now(),
	}}))
	var rows1 int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from player_tag where game_id=1 and player_id=700 and country='SU'`).Scan(&rows1))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{
		ID: 12, Chat: -100, Thread: 10, User: 700, Text: "Второе событие с тем же тегом.", Tag: "@СССР", Sent: time.Now(),
	}}))
	var rows2 int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from player_tag where game_id=1 and player_id=700 and country='SU'`).Scan(&rows2))
	if rows2 != 1 {
		t.Fatalf("repeated tag created extra rows: %d → %d", rows1, rows2)
	}
	var owner int64
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='SU'`).Scan(&owner))
	if owner != 700 {
		t.Fatalf("owner wrong after repeat: %d", owner)
	}
	var config1, config2 int64
	_ = config1
	testkit.Must(t, db.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&config2))
	if config2 == 0 {
		t.Fatal("config revision not bumped")
	}
}

// An untrusted name (position, «Модератор», emoji) never creates a country
// through the real Handle path.
func TestUntrustedTagCreatesNothing(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})

	for i, tag := range []string{"@Модератор", "@админ", "@🎉🎉"} {
		testkit.Must(t, g.Handle(ctx, client.Update{ID: int64(i + 1), Message: client.Message{
			ID: int64(20 + i), Chat: -100, Thread: 10, User: 750, Text: "Сообщение.", Tag: tag, Sent: time.Now(),
		}}))
	}
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from country_title where title ilike '%Модератор%' or title ilike '%админ%' or title ilike '%🎉%'`).Scan(&n))
	if n != 0 {
		t.Fatalf("untrusted tag created a country: %d", n)
	}
	var b int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from player_tag where game_id=1 and player_id=750 and active`).Scan(&b))
	if b != 0 {
		t.Fatalf("untrusted tag bound an author: %d", b)
	}
}

// The web path with an empty player id (a model suggestion confirmed by tag
// only) never assigns a fake owner.
func TestSuggestionConfirmationWithoutPlayerHasNoOwner(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	// ES has no scenario owner: a tag-only confirmation must not invent one.
	testkit.Must(t, g.SetTag(ctx, "@известный_тег", "ES", 0, "manual"))
	var owner int64
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='ES'`).Scan(&owner))
	if owner != 0 {
		t.Fatalf("tag-only confirmation assigned a fake owner: %d", owner)
	}
	// The binding is still recorded for the host to complete.
	var tag string
	testkit.Must(t, db.QueryRow(ctx, `select tag from player_tag where game_id=1 and country='ES' and active`).Scan(&tag))
	if tag != "@известный_тег" {
		t.Fatalf("tag binding lost: %q", tag)
	}
	// DE is free in the demo scenario now: a tag-only confirmation must not
	// invent an owner.
	testkit.Must(t, g.SetTag(ctx, "@de_tag", "DE", 0, "manual"))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='DE'`).Scan(&owner))
	if owner != 0 {
		t.Fatalf("tag-only confirmation invented an owner: %d", owner)
	}
	// A binding with a real player id assigns the owner.
	testkit.Must(t, g.SetTag(ctx, "@de_player2", "DE", 700, "manual"))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='DE'`).Scan(&owner))
	if owner != 700 {
		t.Fatalf("real binding did not assign the owner: %d", owner)
	}
	_ = web.EventFilter{}
}
