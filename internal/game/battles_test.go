//go:build integration

package game

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func TestBattleThreadIsolation(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	var frozen20, frozen21 string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		b20, err := g.registerThread(ctx, tx, 20, "GB", "DE")
		if err != nil {
			return err
		}
		b21, err := g.registerThread(ctx, tx, 21, "GB", "DE")
		if err != nil {
			return err
		}
		for _, item := range []struct {
			thread int64
			msg    int64
			side   string
			text   string
		}{{20, 1, "A", "только для двадцатой ветки"}, {21, 2, "B", "только для двадцать первой"}} {
			if _, err := tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
				values(1,$1,1,$2,1,-100,$3,$4,now(),1,900)`, item.thread, item.msg, item.side, item.text); err != nil {
				return err
			}
		}
		raw20, _ := json.Marshal([]map[string]any{{"Msg": 1, "Rev": 1, "Side": "A"}})
		raw21, _ := json.Marshal([]map[string]any{{"Msg": 2, "Rev": 1, "Side": "B"}})
		frozen20, frozen21 = uuid.NewString(), uuid.NewString()
		if _, err := tx.Exec(ctx, `insert into frozen values($1,20,$2,$3,'1936-06-02','scenario'),($4,21,$5,$6,'1936-06-02','scenario')`,
			frozen20, b20.Round, raw20, frozen21, b21.Round, raw21); err != nil {
			return err
		}
		return nil
	}))
	for _, tc := range []struct {
		frozen string
		thread int64
		want   string
	}{
		{frozen20, 20, "только для двадцатой ветки"},
		{frozen21, 21, "только для двадцать первой"},
	} {
		var round *domain.Round
		testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
			var err error
			round, err = g.battleInput(ctx, tx, &Run{Job: &pb.Job{InputId: tc.frozen}, Meta: Meta{Thread: tc.thread, Round: 1, Day: "1936-06-02"}})
			return err
		}))
		text := ""
		for _, s := range append(append(round.A, round.B...), append(round.Unknown, round.Overrides...)...) {
			text += s.Text
		}
		if text != tc.want {
			t.Fatalf("thread %d saw %q", tc.thread, text)
		}
	}
}

func TestNPCSlotIdempotent(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	// A fresh game starts with an empty NPC list; enable ES as the host would.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, eerr := g.setNPCEnabled(ctx, tx, 900, "ES", true)
		return eerr
	}))
	_, err := g.DB.Exec(ctx, `update game set enabled_at=now()`)
	testkit.Must(t, err)
	var countries int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from country where game_id=1 and player_id is null`).Scan(&countries))
	t.Logf("npc countries=%d cycles=%v step=%v", countries, g.Config.Cycles, g.Config.Step)
	g.Now = func() time.Time { return time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC) }
	_, err = g.DB.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status,generation)
		values(1,'2036-01-01',0,'ES',now(),'waiting',0)`)
	testkit.Must(t, err)
	g.TickNPC(ctx)
	var slots int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from npc_slot`).Scan(&slots))
	if slots != 1 {
		t.Fatalf("due slots=%d", slots)
	}
	g.TickNPC(ctx)
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from npc_slot`).Scan(&slots))
	if slots != 1 {
		t.Fatalf("duplicate slots=%d", slots)
	}
	// Both scheduler instances see the same active slot; no second job appears.
	g.startSlots(ctx)
	g.startSlots(ctx)
	var jobs, distinct int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*),count(distinct dedup) from job where kind='npc'`).Scan(&jobs, &distinct))
	if jobs != 1 || distinct != 1 {
		t.Fatalf("duplicate npc jobs=%d distinct=%d", jobs, distinct)
	}
}

func TestReadMapUnknownPlace(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	var page domain.Page
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		var err error
		page, err = g.knowledge.ReadMap(ctx, tx, &Run{Meta: Meta{Day: "1936-06-02"}}, &pb.MapQuery{Places: []string{"Атлантида"}})
		return err
	}))
	if len(page.Places) != 0 {
		t.Fatalf("invented places: %+v", page.Places)
	}
}

func TestStatusNotIndexed(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	g.SetMessenger(&fakeMessenger{})
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 1, Message: telegram.Message{ID: 1, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 2, Message: telegram.Message{ID: 2, Chat: -100, Thread: 10, User: 101, Text: "Правительство объявило о дороге.", Sent: time.Now()}}))
	if err := g.Handle(ctx, telegram.Update{ID: 3, Message: telegram.Message{ID: 3, Chat: -100, Thread: 10, User: 101, Text: "/status", Reply: 2, Sent: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where body like '/status%' or body like '%%Разобрано%'`).Scan(&n))
	if n != 0 {
		t.Fatalf("service messages indexed: %d", n)
	}
}

var _ = testkit.Must
