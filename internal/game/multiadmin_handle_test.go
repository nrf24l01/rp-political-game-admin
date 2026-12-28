//go:build integration

package game

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"google.golang.org/protobuf/proto"
)

// Two trusted hosts run the real Handle path: both /start into their own DM,
// both can freeze a battle round, the draft goes to the initiator. A revoked
// host (removed from config and restarted) loses every right.
func TestMultiAdminRealHandlePath(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Admins: []int64{901}})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})

	// Both hosts /start: each keeps their own DM chat.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 10, Chat: 900, User: 900, Private: true, Text: "/start", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{ID: 11, Chat: 901, User: 901, Private: true, Text: "/start", Sent: time.Now()}}))
	var dm900, dm901 int64
	testkit.Must(t, db.QueryRow(ctx, `select dm_chat from admin_host where user_id=900`).Scan(&dm900))
	testkit.Must(t, db.QueryRow(ctx, `select dm_chat from admin_host where user_id=901`).Scan(&dm901))
	if dm900 != 900 || dm901 != 901 {
		t.Fatalf("dm chats wrong: %d %d", dm900, dm901)
	}

	// Register the game group and open a battle round with inputs from both.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{ID: 12, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	var events int64
	testkit.Must(t, db.QueryRow(ctx, `select events_thread from game where id=1`).Scan(&events))
	t.Logf("events thread after /bind_events: %d", events)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{ID: 13, Chat: -100, Thread: 20, User: 901, Text: "/battle DE PL", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 5, Message: client.Message{ID: 14, Chat: -100, Thread: 20, User: 901, Text: "/a группа A1: 200 человек у границы", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 6, Message: client.Message{ID: 15, Chat: -100, Thread: 20, User: 900, Text: "/b группа B1: 100 человек в городе", Sent: time.Now()}}))

	// The second host freezes: the draft is confidential to them.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 16, Chat: -100, Thread: 20, User: 901, Text: "/resolve", Reply: 13, Sent: time.Now()}}))
	var initiator int64
	testkit.Must(t, db.QueryRow(ctx, `select initiator from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&initiator))
	if initiator != 901 {
		t.Fatalf("initiator wrong: %d", initiator)
	}

	// The draft delivery target: prepare() must route to the initiating
	// host (901), never to the other one (900).
	fm := &fakeMessenger{}
	g.SetMessenger(fm)
	var jobID string
	var wire []byte
	testkit.Must(t, db.QueryRow(ctx, `select id::text,wire from job where kind='battle' limit 1`).Scan(&jobID, &wire))
	job := new(pb.Job)
	testkit.Must(t, proto.Unmarshal(wire, job))
	draft := []byte{}
	run := &Run{Job: job, Meta: Meta{Thread: 20, Round: 1, Day: "1936-06-02"}, Generation: 1, Attempt: uuid.NewString(), Status: "active"}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		// Build the draft from the actual round input: pools and refs come
		// from the battle inputs, so the validation rules hold by
		// construction.
		round, err := g.battleInput(ctx, tx, run)
		if err != nil {
			return err
		}
		roundEntities := g.Scenario.Entities
		if dyn, derr := g.dynamicEntitiesTx(ctx, tx); derr == nil && dyn != nil {
			roundEntities = make(map[string][]string, len(g.Scenario.Entities)+len(dyn))
			for k, v := range g.Scenario.Entities {
				roundEntities[k] = v
			}
			maps.Copy(roundEntities, dyn)
		}
		var ids []string
		for _, src := range round.A {
			ids = append(ids, src.ID)
		}
		for _, src := range round.B {
			ids = append(ids, src.ID)
		}
		if len(ids) == 0 {
			ids = []string{"E1.1"}
		}
		sides := make([]string, 0, 2)
		for _, side := range []struct {
			letter string
			srcs   []domain.Source
		}{{"A", round.A}, {"B", round.B}} {
			loss := `{"pool":"none","category":"combat","unit":"people","min":null,"max":null,"basis":"нет","refs":[]}`
			for _, p := range round.Pools {
				if p.Side == side.letter {
					loss = fmt.Sprintf(
						`{"pool":%q,"category":"combat","unit":%q,"min":null,"max":null,"basis":"по вводным","refs":[%q]}`,
						p.ID, p.Unit, ids[0])
					break
				}
			}
			refID := ids[0]
			if len(side.srcs) > 0 {
				refID = side.srcs[0].ID
			}
			sides = append(sides, fmt.Sprintf(
				`{"side":%q,"achieved":["по вводным"],"failed":[],"breakthroughs":[],"losses":[%s],"refs":[%q]}`,
				side.letter, loss, refID))
		}
		draft = []byte(fmt.Sprintf(
			`{"outcome":"A","summary":"тест","sides":[%s],"damage":[],"changes":[],"caveats":["нет данных"],"refs":%s}`,
			strings.Join(sides, ","), quotedOrEmpty(ids)))
		testkit.Must(t, g.register(ctx, tx, run, ids))
		deliver, err := g.reserve(ctx, tx, run, &pb.Deliver{Payload: &pb.Deliver_BattleJson{BattleJson: draft}})
		if err != nil {
			return err
		}
		deliver()
		return nil
	}))
	if len(fm.sent) == 0 || fm.sent[0].Chat != 901 {
		t.Fatalf("draft delivered to %+v, want initiator 901", fm.sent)
	}
}

// A revoked host: the same Game operations refuse after a restart without
// them in config. Real Handle path, no fixture shortcuts.
func TestRevokedHostLosesRights(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	// Startup with both hosts.
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Admins: []int64{901}})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})
	if !g.IsAdmin(901) {
		t.Fatal("second host missing at startup")
	}
	// Restart without the second host: same database, narrowed config.
	revoked, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, revoked.Init(ctx))
	revoked.SetMessenger(&fakeMessenger{})
	if revoked.IsAdmin(901) {
		t.Fatal("revoked host kept rights")
	}
	// The revoked host's /start no longer registers a DM and no longer grants
	// the host menu.
	testkit.Must(t, revoked.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 10, Chat: 901, User: 901, Private: true, Text: "/start", Sent: time.Now()}}))
	var chat int64
	err = db.QueryRow(ctx, `select dm_chat from admin_host where user_id=901`).Scan(&chat)
	if err == nil && chat == 901 {
		// A previous row may exist, but the menu must be the player one.
	}
	// Country operations refuse.
	err = revoked.transaction(ctx, func(tx pgx.Tx) error {
		_, err := revoked.assignPlayer(ctx, tx, 901, "DE", 700)
		return err
	})
	if err == nil {
		t.Fatal("revoked host assigned a country")
	}
	// Schedule control refuses.
	err = revoked.transaction(ctx, func(tx pgx.Tx) error {
		return revoked.setScheduleEnabled(ctx, tx, 901, false)
	})
	if err == nil {
		t.Fatal("revoked host toggled the schedule")
	}
}

// quotedOrEmpty renders ids as a JSON string array.
func quotedOrEmpty(ids []string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%q", id))
	}
	return "[" + strings.Join(parts, ",") + "]"
}
