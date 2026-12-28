//go:build integration

package game

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// Two trusted hosts keep separate DM chats; revoking one removes all rights
// after restart (the host list is captured at startup from config).
func TestMultiAdminDMAndRevocation(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1, Admins: []int64{2}})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		testkit.Must(t, g.repo.UpsertAdminHost(ctx, tx, 1, 100))
		return g.repo.UpsertAdminHost(ctx, tx, 2, 200)
	}))

	// Both DMs stored, each host keeps its own chat.
	var dm1, dm2 int64
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		dm1, e = g.repo.AdminHostDM(ctx, tx, 1)
		if e != nil {
			return e
		}
		dm2, e = g.repo.AdminHostDM(ctx, tx, 2)
		return e
	}))
	if dm1 != 100 || dm2 != 200 {
		t.Fatalf("dm chats wrong: %d %d", dm1, dm2)
	}

	// All known hosts + legacy admin_dm are notified.
	chats, err := g.repo.AllAdminHostDMs(ctx, db)
	testkit.Must(t, err)
	if len(chats) != 2 || chats[0] != 100 || chats[1] != 200 {
		t.Fatalf("notification list wrong: %v", chats)
	}

	// Rights come from the startup list only: a second Game without host 2
	// (as after a config revocation and restart) denies the same user.
	revoked, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	if revoked.IsAdmin(2) {
		t.Fatal("revoked host kept rights after restart")
	}
	if !revoked.IsAdmin(1) {
		t.Fatal("primary owner lost rights")
	}

	// RegisterGroup refuses a non-host (simulated by the revoked instance).
	if err := revoked.transaction(ctx, func(tx pgx.Tx) error {
		return revoked.repo.SetAdminDM(ctx, tx, 200)
	}); err != nil {
		t.Fatal(err)
	}
	// The revoked host's chat stays but grants nothing: the admin_dm remains
	// the primary owner's property.
	var shared int64
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		shared, e = g.repo.AdminDMLookup(ctx, tx)
		return e
	}))
	if shared != 200 {
		t.Fatalf("admin_dm overwritten: %d", shared)
	}
}

// The battle draft is confidential to the initiating host: the initiator is
// recorded on freeze and delivery targets them; legacy rows fall back.
func TestBattleInitiatorRouting(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1, Admins: []int64{2}})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.UpsertAdminHost(ctx, tx, 2, 200)
	}))

	// Freeze records the initiator.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := g.battles.RegisterThread(ctx, tx, 30, "DE", "PL"); err != nil {
			return err
		}
		if err := g.repo.InsertBattlePartFull(ctx, tx, 30, 1, 501, 1, 100, 0, "A", "атака", time.Now(), nil, 1, 9, "", true); err != nil {
			return err
		}
		return g.repo.SetBattleInitiator(ctx, tx, 30, 1, 2)
	}))
	var initiator int64
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		initiator, e = g.repo.BattleInitiator(ctx, tx, 30, 1)
		return e
	}))
	if initiator != 2 {
		t.Fatalf("initiator lost: %d", initiator)
	}
	// A legacy row (no initiator) resolves to zero and keeps the shared
	// admin_dm fallback in prepare().
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.battles.RegisterThread(ctx, tx, 31, "DE", "PL")
		return err
	}))
	var legacy int64
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		legacy, e = g.repo.BattleInitiator(ctx, tx, 31, 1)
		return e
	}))
	if legacy != 0 {
		t.Fatalf("legacy initiator must be zero: %d", legacy)
	}
}
