//go:build integration

package game

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// The real Handle path: a fresh post carrying a new country-name tag creates
// the country, binds the author as its player and links the post. A tag
// change re-binds automatically; a manual binding and another player's
// country are never captured.
func TestHandleTagCountryLifecycle(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})
	// The events posts must be recorded: without a resolver every post is
	// rejected as unverified. The fixture resolver recognizes the fixed
	// signature date without a model call.
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		return "1936-06-01", nil
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.SetAdminDM(ctx, tx, 900)
	}))
	// Register the game group and the Events topic like a real install.
	testkit.Must(t, g.Handle(ctx, telegramUpdateShim(1, 10, -100, 900, "/bind_events", "")))
	_, err = g.DB.Exec(ctx, `update game set events_thread=10 where id=1`)
	testkit.Must(t, err)

	// 1. A player posts with the tag «СССР»: the country is created, the
	// author becomes its player and the post is linked.
	testkit.Must(t, g.Handle(ctx, telegramUpdateShim(2, 11, -100, 700, "Мобилизация объявлена.", "@СССР")))
	var code string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and player_id=700 and active`).Scan(&code))
	if code != "SU" {
		t.Fatalf("author country: %q", code)
	}
	var postCountry, postTag string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(country,''),sender_tag from pub_revision where msg_id=11`).
		Scan(&postCountry, &postTag))
	if postCountry != "SU" || postTag != "@СССР" {
		t.Fatalf("post link wrong: %q %q", postCountry, postTag)
	}
	var title string
	testkit.Must(t, db.QueryRow(ctx, `select title from country_title where code='SU'`).Scan(&title))
	if title != "СССР" {
		t.Fatalf("catalog entry wrong: %q", title)
	}

	// 2. A tag change to «Латвия»: the automatic binding follows the tag.
	testkit.Must(t, g.Handle(ctx, telegramUpdateShim(3, 12, -100, 700, "Новая волна мобилизации.", "@Латвия")))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and player_id=700 and active`).Scan(&code))
	if code != "LV" {
		t.Fatalf("tag change not applied: %q", code)
	}
	// Old events keep their stored tag and link.
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(country,''),sender_tag from pub_revision where msg_id=11`).
		Scan(&postCountry, &postTag))
	if postCountry != "SU" || postTag != "@СССР" {
		t.Fatalf("old event rewritten: %q %q", postCountry, postTag)
	}

	// 3. A manual binding wins over the automatic resolution.
	testkit.Must(t, g.SetTag(ctx, "@ручной", "PL", 700, "manual"))
	testkit.Must(t, g.Handle(ctx, telegramUpdateShim(4, 13, -100, 700, "Ещё событие.", "@Латвия")))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and player_id=700 and active`).Scan(&code))
	if code != "PL" {
		t.Fatalf("manual binding overwritten: %q", code)
	}

	// 4. Another player's country is not captured: a second author with the
	// same tag stays unbound while the country keeps its owner (700, the
	// author recognized at step 1). The owner lives in country.player_id —
	// the field the scheduler reads.
	testkit.Must(t, g.Handle(ctx, telegramUpdateShim(5, 14, -100, 701, "Чужая страна.", "@СССР")))
	var suOwner int64
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(player_id,0) from country where code='SU'`).Scan(&suOwner))
	if suOwner != 700 {
		t.Fatalf("SU owner wrong: %d, want 700", suOwner)
	}
	// The second author gets no binding to SU — not active, not historical.
	var bound2 string
	err = db.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and player_id=701 and active`).Scan(&bound2)
	if err == nil && bound2 == "SU" {
		t.Fatalf("second author captured a bound tag: %q", bound2)
	}
	var hist int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from player_tag
		where game_id=1 and player_id=701 and country='SU'`).Scan(&hist))
	if hist != 0 {
		t.Fatalf("second author has a historical SU binding: %d", hist)
	}

	// 5. A position title never creates a country.
	testkit.Must(t, g.Handle(ctx, telegramUpdateShim(6, 15, -100, 702, "Назначение.", "@Министр обороны Латвии")))
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from country_title where title ilike '%Министр%'`).Scan(&n))
	if n != 0 {
		t.Fatal("position created a country")
	}
}

func telegramUpdateShim(updateID, msgID, chat, user int64, text, tag string) telegram.Update {
	return telegram.Update{ID: updateID, Message: telegram.Message{
		ID: msgID, Chat: chat, Thread: 10, User: user, Text: text, Tag: tag, Sent: time.Now(),
	}}
}
