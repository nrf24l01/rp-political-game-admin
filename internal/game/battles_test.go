//go:build integration

package game

import (
	"encoding/json"
	"strings"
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

// A calculation never follows a later change: the snapshot pinned at click
// time keeps the exact text, sides and initiator, and the next calculation
// (no new rounds in between) sees the edit, the re-side and the head bump.
func TestBattleSnapshotStableAcrossChanges(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := g.registerThread(ctx, tx, 30, "SU", "US"); err != nil {
			return err
		}
		// One message, two parts: the full text travels.
		for i, part := range []string{"первая часть вводной", "вторая часть вводной"} {
			if err := g.repo.InsertBattlePartFull(ctx, tx, 30, 1, 5, 1, 100, int(i), "A", part, time.Now(), nil, int64(5+i), 900, "", false); err != nil {
				return err
			}
		}
		return nil
	}))
	var first *pb.Job
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		// The world projection the calculation pins its context to.
		var ready int64
		if err := tx.QueryRow(ctx, `select ready from game where id=1`).Scan(&ready); err != nil {
			return err
		}
		facts, merr := json.Marshal(g.Scenario.Initial())
		if merr != nil {
			return merr
		}
		if _, err := tx.Exec(ctx, `insert into snapshot(game_id,seq,game_day,facts,plans,source_map)
			values(1,$1,'1936-06-02',$2,'[]','{}') on conflict (game_id,seq) do nothing`, ready, facts); err != nil {
			return err
		}
		var err error
		first, err = g.freezeRound(ctx, tx, 30, 900)
		return err
	}))
	run := func(job *pb.Job) *domain.Round {
		t.Helper()
		var round *domain.Round
		testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
			var err error
			round, err = g.battleInput(ctx, tx, &Run{Job: &pb.Job{InputId: job.InputId}, Meta: Meta{Thread: 30, Round: 1, Day: "1936-06-02"}})
			return err
		}))
		return round
	}
	texts := func(round *domain.Round) string {
		t.Helper()
		var joined strings.Builder
		for _, group := range [][]domain.Source{round.A, round.B, round.Overrides, round.Unknown} {
			for _, src := range group {
				joined.WriteString(src.Text)
			}
		}
		return joined.String()
	}
	// The first draft: both parts of the message, the real revs, the pinned
	// sides and the pinned initiator.
	snap := run(first)
	if snap.PartyA != "SU" || snap.PartyB != "US" {
		t.Fatalf("snapshot parties=%q/%q", snap.PartyA, snap.PartyB)
	}
	if texts(snap) != "первая часть вводнойвторая часть вводной" {
		t.Fatalf("snapshot lost parts: %q", texts(snap))
	}
	// Both parts of the same revision share the real E<msg>.<rev> id.
	if snap.A[0].ID != "E5.1" || snap.A[1].ID != "E5.1" {
		t.Fatalf("snapshot revs wrong: %q %q", snap.A[0].ID, snap.A[1].ID)
	}
	var initiator int64
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (e error) {
		initiator, e = g.repo.FrozenInitiator(ctx, tx, first.InputId)
		return e
	}))
	if initiator != 900 {
		t.Fatalf("initiator lost: %d", initiator)
	}
	// Changes arrive while the calculation runs: an edit of the same
	// message (a new revision), a re-side and a head bump.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.InsertBattlePartFull(ctx, tx, 30, 1, 5, 2, 100, 0, "A", "отредактированный текст вводной", time.Now(), nil, 7, 900, "", false); err != nil {
			return err
		}
		if err := g.repo.SetParties(ctx, tx, 30, 1, "US", "SU"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update game set head=head+1 where id=1`)
		return err
	}))
	// The pinned snapshot is unchanged.
	if again := run(first); texts(again) != "первая часть вводнойвторая часть вводной" || again.PartyA != "SU" {
		t.Fatalf("snapshot followed a change: %q %q/%q", texts(again), again.PartyA, again.PartyB)
	}
	// The next calculation (no new rounds) sees the changes: the edit and
	// the re-side.
	testkit.Must(t, func() error {
		_, e := g.DB.Exec(ctx, `update job set status='done' where id=$1`, first.JobId)
		return e
	}())
	var second *pb.Job
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		var err error
		second, err = g.freezeRound(ctx, tx, 30, 900)
		return err
	}))
	if second == nil || second.JobId == first.JobId || second.InputId == first.InputId {
		t.Fatalf("rerun reused the job: %+v", second)
	}
	redone := run(second)
	if texts(redone) != "отредактированный текст вводной" {
		t.Fatalf("new calculation missed the edit: %q", texts(redone))
	}
	if redone.PartyA != "US" || redone.PartyB != "SU" {
		t.Fatalf("new calculation missed the re-side: %q/%q", redone.PartyA, redone.PartyB)
	}
}
