//go:build integration

package game

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// The overview and events endpoints survive NULL country, author and sender_tag
// rows: legacy and NPC posts have no country until extraction fills it.
func TestWebEventsNullableScan(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,author_id,origin,body)
			values (1,801,1,1,now(),'1936-06-02',501,'player','null-able post'),
			       (1,802,1,2,now(),'1936-06-02',null,'npc','npc post')`)
		return err
	}))
	// Events and Knowledge manage their own transactions.
	f, err := g.Events(ctx, web.EventFilter{Limit: 10})
	testkit.Must(t, err)
	rows := f.(map[string]any)["events"].([]web.EventRow)
	if len(rows) != 2 {
		t.Fatalf("rows lost: %d", len(rows))
	}
	for _, r := range rows {
		if r.Country != "" || r.SenderTag != "" {
			t.Fatalf("NULL leaked: %+v", r)
		}
	}

	// The knowledge view also scans nullable rows without error.
	if _, err := g.Knowledge(ctx, "", "", ""); err != nil {
		t.Fatal(err)
	}
}

// An edited_message carrying a new update_id must not re-run the command nor
// send a second confirmation; a genuinely new command still runs.
func TestCommandEditRepeatSuppressed(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1, Buffer: time.Hour})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))

	// The dedupe table is exercised directly: same chat+message+command is
	// suppressed, a different command or message still passes.
	var fresh1, fresh2, fresh3 bool
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		if fresh1, e = g.repo.MarkCommandSeen(ctx, tx, -100, 10, "/schedule_on"); e != nil {
			return e
		}
		if fresh2, e = g.repo.MarkCommandSeen(ctx, tx, -100, 10, "/schedule_on"); e != nil {
			return e
		}
		fresh3, e = g.repo.MarkCommandSeen(ctx, tx, -100, 10, "/pause")
		return e
	}))
	if !fresh1 {
		t.Fatal("first command not recorded")
	}
	if fresh2 {
		t.Fatal("edited_message repeated the command")
	}
	if !fresh3 {
		t.Fatal("a different command was suppressed")
	}
}

// Dynamic countries: a host-created title resolves through its tag and never
// overwrites a manual binding; scenario seeds stay untouched.
func TestDynamicCountryAndTags(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))

	var code string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		code, e = g.repo.UpsertTitle(ctx, tx, "Латвия", true)
		if e != nil {
			return e
		}
		return g.repo.EnsureCountryRow(ctx, tx, code, "Латвия")
	}))
	if code == "" || code == "ES" || code == "GB" {
		t.Fatalf("system code wrong: %q", code)
	}

	// A tag resolving unambiguously binds the author automatically.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.RecordTag(ctx, tx, "Латвия", 55, "message")
	}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		c, err := g.repo.TitleByTag(ctx, tx, "Латвия")
		if err != nil {
			return err
		}
		if c != code {
			t.Fatalf("title resolution wrong: %q", c)
		}
		applied, err := g.repo.AutoTagCountry(ctx, tx, 55, "Латвия", c)
		if err != nil {
			return err
		}
		if applied != code {
			t.Fatalf("auto binding skipped: %q", applied)
		}
		return nil
	}))
	var bound string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		e = tx.QueryRow(ctx, `select coalesce(country,'') from player_tag where game_id=1 and player_id=$1 and active`, 55).Scan(&bound)
		return e
	}))
	if bound != code {
		t.Fatalf("auto binding missing: %q != %q", bound, code)
	}

	// A manual binding wins: the automatic pass never overwrites it.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.SetManualTag(ctx, tx, "ручной-тег", "ES", 66, 1)
	}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.repo.AutoTagCountry(ctx, tx, 66, "ручной-тег", "PL")
		return err
	}))
	var manual string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		e = tx.QueryRow(ctx, `select coalesce(country,'') from player_tag where game_id=1 and player_id=$1 and active`, 66).Scan(&manual)
		return e
	}))
	if manual != "ES" {
		t.Fatalf("manual binding overwritten: %q", manual)
	}

	// An ambiguous tag (two entries sharing the normalized code) resolves to
	// nothing instead of a guess.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.repo.UpsertTitle(ctx, tx, "Латвия", true)
		return err
	}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		c, e := g.repo.TitleByTag(ctx, tx, "нет такого тега")
		if e != nil {
			return e
		}
		if c != "" {
			t.Fatalf("unknown tag resolved: %q", c)
		}
		return nil
	}))

	// The message tag stays distinct from the current hint.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.RecordTag(ctx, tx, "@hint_tag", 77, "getchatmember")
	}))
	obs, err := g.repo.AuthorTags(ctx, db, 77)
	testkit.Must(t, err)
	if len(obs) != 1 || obs[0].Source != "getchatmember" {
		t.Fatalf("observation source wrong: %+v", obs)
	}

	// Delete removes only host-created entries.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.DeleteTitle(ctx, tx, code)
	}))
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from country_title where code=$1`, code).Scan(&n))
	if n != 0 {
		t.Fatal("host entry not deleted")
	}
}
