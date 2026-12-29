//go:build integration

package game

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func TestAdminSecretWizardAndBattleButtons(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	admin := telegram.Update{ID: 1, Message: telegram.Message{ID: 10, Chat: 900, User: 900, Private: true}}

	// Fixture: demo assignments were removed from scenario.json — the
	// test needs players on DE/GB and creates them through the real
	// assignment path. SetTag opens its own transaction, so it must run
	// before this g.transaction block (a nested InTx on the same conn
	// would deadlock).
	testkit.Must(t, g.SetTag(ctx, "@de_fix", "DE", 101, "manual"))
	testkit.Must(t, g.SetTag(ctx, "@gb_fix", "GB", 102, "manual"))

	// Main menu and wizard navigation.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		main := g.mainMenu(ctx, tx, 900, 900, 0)
		if len(main.Buttons) < 2 {
			t.Fatal("main menu has no buttons")
		}
		outs, err := g.runAction(ctx, tx, admin, "flow:secret")
		if err != nil {
			return err
		}
		if len(outs) != 1 || len(outs[0].Buttons) == 0 {
			t.Fatal("secret wizard missing buttons")
		}
		for _, cmd := range []string{"secret:country:DE", "secret:country:GB", "secret:next", "secret:until:none"} {
			if _, err := g.runAction(ctx, tx, admin, cmd); err != nil {
				return err
			}
		}
		var textOuts []telegram.Out
		if err := g.handlePrivateText(ctx, tx, telegram.Message{Chat: 900, User: 900, Private: true, Text: "ТЕСТ_СЕКРЕТ"}, &textOuts); err != nil {
			return err
		}
		if len(textOuts) == 0 {
			t.Fatal("secret confirmation missing")
		}
		return nil
	}))
	var body, parties string
	var audience []int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select body,array_to_string(parties,','),audience from restricted_note where body='ТЕСТ_СЕКРЕТ'`).Scan(&body, &parties, &audience))
	if parties != "DE,GB" && parties != "GB,DE" {
		t.Fatalf("parties=%q", parties)
	}
	seen := map[int64]bool{}
	for _, id := range audience {
		seen[id] = true
	}
	if !seen[900] || !seen[101] || !seen[102] {
		t.Fatalf("audience=%v", audience)
	}
	var access int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select access_revision from game`).Scan(&access))
	if access != 1 {
		t.Fatalf("access_revision=%d", access)
	}

	// Battle control from DM button: resolve queues one job and the
	// «Расчёт начат» notice goes only to the initiator's DM.
	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version) values(1,20,1,1,'GB','DE','open',0)`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
		values(1,20,1,5,1,-100,'A','200 человек',now(),5,900)`)
	testkit.Must(t, err)
	var dmNotice string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.runAction(ctx, tx, admin, "battle:1:resolve")
		if err != nil {
			return err
		}
		for _, o := range outs {
			if o.Chat == -100 {
				t.Fatalf("calculation notice leaked to the group: %+v", o)
			}
			if o.Chat == 900 && strings.Contains(o.Text, "Расчёт начат") {
				dmNotice = o.Text
			}
		}
		return nil
	}))
	var statuses int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='battle'`).Scan(&statuses))
	if statuses != 1 || dmNotice == "" {
		t.Fatalf("battle job=%d dm notice=%q", statuses, dmNotice)
	}
	// A second press while the calculation is in flight must not duplicate it.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.runAction(ctx, tx, admin, "battle:1:resolve")
		if err != nil {
			return err
		}
		if len(outs) == 0 || !strings.Contains(outs[0].Text, "выполняется") {
			t.Fatalf("duplicate calculation not rejected: %+v", outs)
		}
		return nil
	}))

	// A participant can simply write a question in DM without /ask.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		var outs []telegram.Out
		if err := g.handlePrivateText(ctx, tx, telegram.Message{Chat: 777, User: 101, Private: true, Text: "Есть ли охрана на R7?"}, &outs); err != nil {
			return err
		}
		if len(outs) != 1 || len(outs[0].Text) == 0 {
			t.Fatal("player question not acknowledged")
		}
		return nil
	}))
	var qBody string
	testkit.Must(t, g.DB.QueryRow(ctx, `select body from question_input limit 1`).Scan(&qBody))
	if qBody != "Есть ли охрана на R7?" {
		t.Fatalf("question=%q", qBody)
	}
}

func TestAdminTogglesNPCCountry(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	admin := telegram.Update{ID: 1, Message: telegram.Message{ID: 10, Chat: 900, User: 900, Private: true}}
	var detail telegram.Out
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.countryDetail(ctx, tx, 900, 900, 0, "ES")
		if err != nil {
			return err
		}
		detail = outs[0]
		// A fresh game starts with an empty NPC list; ES must be off until
		// the host enables it.
		if !strings.Contains(detail.Text, "выключена") {
			t.Fatalf("ES enabled by default: %q", detail.Text)
		}
		return nil
	}))
	// Turn the neural network on for ES from the button.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.runAction(ctx, tx, admin, "country:ES:npcon")
		return err
	}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.countryDetail(ctx, tx, 900, 900, 0, "ES")
		if err != nil {
			return err
		}
		detail = outs[0]
		if !strings.Contains(detail.Text, "включены") {
			t.Fatalf("ES not enabled after npcon: %q", detail.Text)
		}
		return nil
	}))
	// Turn the neural network off for ES from the button.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.runAction(ctx, tx, admin, "country:ES:npcoff")
		return err
	}))
	var enabled bool
	testkit.Must(t, g.DB.QueryRow(ctx, `select npc_enabled from country where code='ES'`).Scan(&enabled))
	if enabled {
		t.Fatal("ES still enabled")
	}
	// Disabled country gets no due slot and its old waiting slots are cancelled.
	g.Now = func() time.Time { return time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC) }
	_, err := g.DB.Exec(ctx, `update game set enabled_at=now()`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status,generation)
		values(1,'2036-01-01',0,'ES',now(),'waiting',0)`)
	testkit.Must(t, err)
	g.TickNPC(ctx)
	var esSlots int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from npc_slot where country_code='ES' and status in ('waiting','prepared','active','sending')`).Scan(&esSlots))
	if esSlots != 0 {
		t.Fatalf("disabled ES got scheduled slots: %d", esSlots)
	}
	// Enable it back: it can be scheduled again.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.runAction(ctx, tx, admin, "country:ES:npcon")
		return err
	}))
	testkit.Must(t, g.DB.QueryRow(ctx, `select npc_enabled from country where code='ES'`).Scan(&enabled))
	if !enabled {
		t.Fatal("ES not re-enabled")
	}
	// A player country cannot be toggled.
	var playerCountry int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from country where code='GB' and npc_order is null`).Scan(&playerCountry))
	if playerCountry != 1 {
		t.Fatal("GB must stay a player country")
	}
}

// The war finishing is a host's explicit private action: «Завершить
// войну» opens the text flow, only a host may submit the final text, the
// war id travels in the wizard state, and the outcome reaches the
// finishing call verbatim.
func TestFinishWarFlow(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	admin := telegram.Update{ID: 1, Message: telegram.Message{ID: 10, Chat: 900, User: 900, Private: true}}

	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version) values(1,20,1,1,'GB','DE','open',0)`)
	testkit.Must(t, err)

	// The war card offers «Завершить войну» bound to the war's topic.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.runAction(ctx, tx, admin, "battle:1")
		if err != nil {
			return err
		}
		if len(outs) == 0 {
			t.Fatal("war card missing")
		}
		found := false
		for _, row := range outs[0].Buttons {
			for _, b := range row {
				if b.Text == "Завершить войну" && b.Data != "" {
					found = true
				}
			}
		}
		if !found {
			t.Fatal("finish button missing")
		}
		_, err = g.runAction(ctx, tx, admin, "flow:finish:20")
		return err
	}))

	// A non-host's text is refused without finishing the war.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		var outs []telegram.Out
		if err := g.handlePrivateText(ctx, tx, telegram.Message{Chat: 500, User: 500, Private: true, Text: "не итог"}, &outs); err != nil {
			return err
		}
		return nil
	}))
	var open int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from battle where game_id=1 and thread_id=20 and status='open'`).Scan(&open))
	if open != 1 {
		t.Fatal("war must stay open")
	}

	// The host's text is recorded as the real chronicle outcome: one
	// admin-origin record with a negative message id, and the war is
	// closed. The text must reach the record verbatim, and no stub is
	// involved.
	finishText := "Война окончена: победила сторона А."
	var finOuts []telegram.Out
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.handlePrivateText(ctx, tx, telegram.Message{Chat: 900, User: 900, Private: true, Text: finishText}, &finOuts)
	}))
	if len(finOuts) == 0 || !strings.Contains(finOuts[0].Text, "записан в историю") {
		t.Fatalf("finish confirmation missing: %+v", finOuts)
	}
	var body, origin string
	var msg int64
	testkit.Must(t, g.DB.QueryRow(ctx,
		`select p.body,p.origin,p.msg_id from pub_revision p where p.game_id=1 and p.origin='admin' and p.msg_id<0
		order by p.seq desc limit 1`).Scan(&body, &origin, &msg))
	if origin != "admin" || msg >= 0 || !strings.Contains(body, finishText) {
		t.Fatalf("outcome record wrong: origin=%s msg=%d body=%q", origin, msg, body)
	}
	var linked int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from war_post where thread_id=20 and msg_id=$1`, msg).Scan(&linked))
	if linked != 1 {
		t.Fatalf("outcome not linked to the war: %d", linked)
	}
	var status string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status from battle where game_id=1 and thread_id=20`).Scan(&status))
	if status != "closed" {
		t.Fatalf("war not closed: %s", status)
	}
}

func TestGroupRegistrationViaReg(t *testing.T) {
	p, _ := testkit.Database(t)
	s := testkit.Server(t)
	b := testkit.Connect(t, s.ClientURL(), "game")
	g, err := New(p, b, Config{Admin: 900, BotID: 42, TZ: "UTC", Cycles: []string{"11:00", "19:00"}, Step: 5 * time.Minute, Window: 15 * time.Minute, Buffer: 48 * time.Hour, Scenario: "../../data/scenario.json"})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(t.Context()))
	g.SetMessenger(&fakeMessenger{})
	// Test date resolver: the signature date is the current calendar day.
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		var day string
		if err := p.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
			return "", err
		}
		return day, nil
	}
	ctx := t.Context()
	// Before /reg group posts are ignored.
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 1, Message: telegram.Message{ID: 2, Chat: -555, Thread: 10, User: 101, Text: "Ранний пост", Sent: time.Now()}}))
	var n int
	testkit.Must(t, p.QueryRow(ctx, `select count(*) from pub_revision`).Scan(&n))
	if n != 0 {
		t.Fatal("unregistered group was indexed")
	}
	// /reg in the Events topic registers both group and topic.
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 2, Message: telegram.Message{ID: 3, Chat: -555, Thread: 10, User: 900, Text: "/reg", Sent: time.Now(), Title: "1936 Group"}}))
	var chat, events int64
	testkit.Must(t, p.QueryRow(ctx, `select tg_chat,events_thread from game`).Scan(&chat, &events))
	if chat != -555 || events != 10 {
		t.Fatalf("binding chat=%d events=%d", chat, events)
	}
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 3, Message: telegram.Message{ID: 4, Chat: -555, Thread: 10, User: 101, Text: "Пост в события", Sent: time.Now()}}))
	testkit.Must(t, p.QueryRow(ctx, `select count(*) from pub_revision`).Scan(&n))
	if n != 1 {
		t.Fatalf("post after /reg not indexed: %d", n)
	}
}
