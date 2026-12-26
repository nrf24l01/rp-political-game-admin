//go:build integration

package game

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func player(t *testing.T, g *Game, code string) int64 {
	t.Helper()
	var id int64
	if err := g.DB.QueryRow(context.Background(), `select coalesce(player_id,0) from country where game_id=1 and code=$1`, code).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestAssignCommandAndButtonAreOneOperation checks that both interfaces reach the
// same transaction and produce the same final state, including errors.
func TestAssignCommandAndButtonAreOneOperation(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	admin := client.Update{ID: 1, Message: client.Message{ID: 10, Chat: 900, User: 900, Private: true}}

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{
		ID: 11, Chat: 900, User: 900, Private: true, Text: "/assign DE 101", Sent: time.Now(),
	}}))
	if got := player(t, g, "DE"); got != 101 {
		t.Fatalf("command path: player=%d", got)
	}
	// Repeat is idempotent and does not bump the revision twice.
	var rev1, rev2 int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&rev1))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{
		ID: 12, Chat: 900, User: 900, Private: true, Text: "/assign DE 101", Sent: time.Now(),
	}}))
	testkit.Must(t, g.DB.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&rev2))
	if rev1 != rev2 {
		t.Fatalf("repeat assignment bumped revision %d -> %d", rev1, rev2)
	}

	// Button path (wizard) must apply the same operation.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := g.runAction(ctx, tx, admin, "flow:assign:DE"); err != nil {
			return err
		}
		var outs []client.Out
		return g.handlePrivateText(ctx, tx, client.Message{Chat: 900, User: 900, Private: true, Text: "102"}, &outs)
	}))
	if got := player(t, g, "DE"); got != 102 {
		t.Fatalf("button path: player=%d", got)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&rev1))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := g.runAction(ctx, tx, admin, "flow:assign:DE"); err != nil {
			return err
		}
		var outs []client.Out
		return g.handlePrivateText(ctx, tx, client.Message{Chat: 900, User: 900, Private: true, Text: "102"}, &outs)
	}))
	testkit.Must(t, g.DB.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&rev2))
	if rev1 != rev2 {
		t.Fatal("repeated button assignment is not idempotent")
	}

	// A non-admin and an invalid id must not change anything.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{
		ID: 13, Chat: 900, User: 555, Private: true, Text: "/assign DE 103", Sent: time.Now(),
	}}))
	if got := player(t, g, "DE"); got != 102 {
		t.Fatalf("non-admin changed owner: %d", got)
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{
		ID: 14, Chat: 900, User: 900, Private: true, Text: "/assign DE 0", Sent: time.Now(),
	}}))
	if got := player(t, g, "DE"); got != 102 {
		t.Fatalf("invalid player changed owner: %d", got)
	}
}

func TestAssignCancelsPreparedSlots(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	_, err := g.DB.Exec(ctx, `insert into job(id,game_id,kind,dedup,input_id,expected,status,bundle_version,expires_at,generation,meta,wire)
		values(gen_random_uuid(),1,'npc','x','x','{}','accepted','t',now()+interval '1 hour',1,'{}','\x')`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status)
		values(1,current_date,0,'ES',now()+interval '10 minutes','prepared')`)
	testkit.Must(t, err)

	assignment, err := func() (Assignment, error) {
		var a Assignment
		err := g.transaction(ctx, func(tx pgx.Tx) error {
			var e error
			a, e = g.assignPlayer(ctx, tx, 900, "es", 101)
			return e
		})
		return a, err
	}()
	if err != nil {
		t.Fatal(err)
	}
	if !assignment.Changed || assignment.CancelledSlots != 1 {
		t.Fatalf("%+v", assignment)
	}
	var status string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status from npc_slot where country_code='ES'`).Scan(&status))
	if status != "cancelled" {
		t.Fatalf("slot status=%s", status)
	}
}

func TestAssignErrorsDistinct(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	cases := []struct {
		name string
		run  func() error
		want error
	}{
		{"forbidden", func() error {
			return txErr(g, ctx, func(tx pgx.Tx) error { _, e := g.assignPlayer(ctx, tx, 1, "DE", 101); return e })
		}, ErrForbidden},
		{"player", func() error {
			return txErr(g, ctx, func(tx pgx.Tx) error { _, e := g.assignPlayer(ctx, tx, 900, "DE", -1); return e })
		}, ErrInvalidPlayer},
		{"country", func() error {
			return txErr(g, ctx, func(tx pgx.Tx) error { _, e := g.assignPlayer(ctx, tx, 900, "ZZ", 101); return e })
		}, ErrCountryMissing},
	}
	for _, c := range cases {
		if err := c.run(); err != c.want {
			t.Errorf("%s: %v want %v", c.name, err, c.want)
		}
	}
}

func txErr(g *Game, ctx context.Context, fn func(pgx.Tx) error) error {
	return g.transaction(ctx, fn)
}
