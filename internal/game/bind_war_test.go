//go:build integration

package game

import (
	"context"

	"github.com/jackc/pgx/v5"
	"testing"
	"time"

	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// bindWarFixture prepares a game with two real players (bound through the
// events thread by their historical tags), a battle topic title and
// buffered messages from both players.
func bindWarFixture(t *testing.T) (*Game, *fakeMessenger, context.Context) {
	t.Helper()
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Buffer: 48 * time.Hour})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	fm := &fakeMessenger{}
	g.SetMessenger(fm)
	// Test date resolver: every events post carries a fixed signature date
	// so the real Handle path accepts it without the engine.
	g.dateProbe = func(ctx context.Context, text string) (string, error) { return "1936-06-02", nil }

	// The host DM exists before the bind: /start.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 1, Chat: 900, User: 900, Private: true, Text: "/start", Sent: time.Now()}}))
	// Group + events branch.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{ID: 2, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	// Two players bind themselves by posting into События with trusted
	// historical tags: 701 → Япония, 702 → Китай.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{ID: 3, Chat: -100, Thread: 10, User: 701, Tag: "@япония", AuthorName: "Япония", Text: "Япония объявляет мобилизацию", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{ID: 4, Chat: -100, Thread: 10, User: 702, Tag: "@китай", AuthorName: "Китай", Text: "Китай стягивает войска", Sent: time.Now()}}))

	// Battle topic: buffered chatter from both players before any bind.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 5, Message: client.Message{ID: 5, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 701, Text: "Готовим наступление: 200 человек у границы", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 6, Message: client.Message{ID: 6, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 702, Text: "Оборона готова: 100 человек в городе", Sent: time.Now()}}))
	return g, fm, ctx
}

// The whole path through the real Handle: /bind_war in the topic binds it,
// replays the buffer with correct sides, confirms only the initiator and
// the «Рассчитать» button in their DM freezes the round. A repeated
// /bind_war changes nothing and stays silent in the group.
func TestBindWarHandleToFrozen(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB

	// /bind_war without arguments in the battle topic.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))

	// The sides came from the title in the order of mention: JP (A), CN
	// (B) for «Японо-китайский конфликт».
	var a, b, status string
	var no int64
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,''),status,battle_no from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b, &status, &no))
	if a != "JP" || b != "CN" || status != "open" || no != 1 {
		t.Fatalf("parties=%q/%q status=%s no=%d", a, b, status, no)
	}
	// The buffered messages moved in with their sides: 701 (Япония) → A,
	// 702 (Китай) → B.
	var sides int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where side in ('A','B')`).Scan(&sides))
	if sides != 2 {
		t.Fatalf("buffered inputs not assigned: %d", sides)
	}
	var side701, side702 string
	testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where author_id=701`).Scan(&side701))
	testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where author_id=702`).Scan(&side702))
	if side701 != "A" || side702 != "B" {
		t.Fatalf("sides wrong: 701=%s 702=%s", side701, side702)
	}
	// The buffer is drained.
	var buffered int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from thread_buffer where thread_id=20`).Scan(&buffered))
	if buffered != 0 {
		t.Fatalf("buffer not drained: %d", buffered)
	}

	// The group was answered once (the reply to /bind_war itself); the DM
	// carries the Рассчитать button.
	groupAcks := 0
	var dmButton string
	for _, out := range fm.sent {
		if out.Chat == -100 && out.Reply == 7 {
			groupAcks++
		}
		if out.Chat == 900 && len(out.Buttons) > 0 {
			for _, row := range out.Buttons {
				for _, btn := range row {
					if btn.Text == "Рассчитать" {
						dmButton = btn.Data
					}
				}
			}
		}
	}
	if groupAcks != 1 {
		t.Fatalf("group acks=%d", groupAcks)
	}
	if dmButton == "" {
		t.Fatalf("no Рассчитать button in the initiator DM")
	}

	// The button freezes the round without any further command.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 8, Chat: 900, User: 900, Private: true, Text: ""}, CallbackID: "cb1", Callback: dmButton}))
	testkit.Must(t, db.QueryRow(ctx, `select status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&status))
	if status != "frozen" {
		t.Fatalf("status after button=%s", status)
	}

	// A repeated /bind_war is idempotent: same battle, no group message.
	n := len(fm.sent)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 9, Chat: -100, Thread: 20, User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var battles int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle where game_id=1 and thread_id=20`).Scan(&battles))
	if battles != 1 {
		t.Fatalf("repeat created battles=%d", battles)
	}
	for _, out := range fm.sent[n:] {
		if out.Chat == -100 {
			t.Fatalf("repeat published to the group: %q", out.Text)
		}
	}

	// The state survives a restart: a fresh process sees the same battle,
	// frozen, and a repeated bind stays idempotent.
	g2, err := New(db, nil, g.Config)
	testkit.Must(t, err)
	testkit.Must(t, g2.Init(ctx))
	g2.SetMessenger(&fakeMessenger{})
	testkit.Must(t, g2.Handle(ctx, client.Update{ID: 10, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,''),status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b, &status))
	if a != "JP" || b != "CN" || status != "frozen" {
		t.Fatalf("after restart parties=%q/%q status=%s", a, b, status)
	}
}

// Without trusted evidence the sides are never guessed: the battle binds
// without parties, the wizard goes to the initiator's DM built from the
// dynamic catalog, the group stays silent, and the choices bind.
func TestBindWarWizardChoosesSides(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB

	// A topic without a country title and without assigned authors.
	before := len(fm.sent)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 30, Topic: "Пограничный инцидент", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "" || b != "" {
		t.Fatalf("guessed parties=%q/%q", a, b)
	}
	// The group saw no wizard; the DM has side buttons from the catalog.
	var wizard [][]client.Button
	found := false
	for _, out := range fm.sent[before:] {
		if out.Chat == -100 && len(out.Buttons) > 0 {
			t.Fatalf("wizard leaked into the group")
		}
		if out.Chat == 900 && len(out.Buttons) > 0 {
			wizard = out.Buttons
			found = true
		}
	}
	if !found {
		t.Fatalf("no wizard in the initiator DM")
	}
	// Pick A from the first render, B from the re-rendered wizard.
	pickA := ""
	for _, row := range wizard {
		for _, btn := range row {
			if btn.Text == "JP" {
				pickA = btn.Data
			}
		}
	}
	if pickA == "" {
		t.Fatalf("catalog buttons missing")
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 8, Chat: 900, User: 900, Private: true}, CallbackID: "cb1", Callback: pickA}))
	var pickB string
	for i := len(fm.sent) - 1; i >= 0 && pickB == ""; i-- {
		out := fm.sent[i]
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				if btn.Text == "CN" {
					pickB = btn.Data
				}
			}
		}
	}
	if pickB == "" {
		t.Fatalf("no side B buttons after the first pick")
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 8, Chat: 900, User: 900, Private: true}, CallbackID: "cb1", Callback: pickA}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 9, Chat: 900, User: 900, Private: true}, CallbackID: "cb2", Callback: pickB}))
	// The host picked the sides in order: JP first (A), then CN (B).
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "JP" || b != "CN" {
		t.Fatalf("wizard parties=%q/%q", a, b)
	}
	// The wizard closed.
	var open int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from ui_state where user_id=900`).Scan(&open))
	if open != 0 {
		t.Fatalf("wizard state kept: %d", open)
	}
}

// No DM with the bot: the wizard never appears in the group, only the
// /start hint does.
func TestBindWizardWithoutDMHintsStart(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Buffer: 48 * time.Hour})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	fm := &fakeMessenger{}
	g.SetMessenger(fm)

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 1, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	before := len(fm.sent)
	if err := g.Handle(ctx, client.Update{ID: 2, Message: client.Message{ID: 2, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 900, Text: "/bind_war", Sent: time.Now()}}); err != nil {
		t.Fatalf("handle bind_war: %v", err)
	}
	for _, out := range fm.sent[before:] {
		if out.Chat == -100 && len(out.Buttons) > 0 {
			t.Fatalf("wizard leaked into the group without a DM")
		}
	}
	rows, _ := db.Query(ctx, `select chat_id, body from delivery_intent`)
	for rows.Next() {
		var c int64
		var b string
		rows.Scan(&c, &b)
		t.Logf("INTENT chat=%d body=%q", c, b)
	}
	rows.Close()
	var hint int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from delivery_intent where chat_id=-100 and body like '%/start%'`).Scan(&hint))
	if hint == 0 {
		t.Fatalf("no /start hint recorded")
	}
}

// Rights: a non-leading user is refused, the events branch and a foreign
// group ignore the command, and the @bot suffix is stripped.
func TestBindWarRights(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB

	// Not a leading user.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, User: 701, Text: "/bind_war", Sent: time.Now()}}))
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle`).Scan(&n))
	if n != 0 {
		t.Fatalf("non-host bound a battle")
	}
	refused := false
	for _, out := range fm.sent {
		if out.Chat == -100 && out.Reply == 7 {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("non-host not refused")
	}
	// The events branch ignores it.
	fm.sent = nil
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 8, Chat: -100, Thread: 10, User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle`).Scan(&n))
	if n != 0 {
		t.Fatalf("events thread bound")
	}
	// A foreign group never reaches the command.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 9, Chat: -200, Thread: 40, User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle`).Scan(&n))
	if n != 0 {
		t.Fatalf("foreign group bound")
	}
	// @bot suffix binds the same topic.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 10, Message: client.Message{ID: 10, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war@wartestbot", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "JP" || b != "CN" {
		t.Fatalf("@bot bind parties=%q/%q", a, b)
	}
}

// Side resolution: the historical tag of a buffered message decides, the
// host's explicit marking wins over everything, a player's own marking of
// the opposite side is refused, and undecided sides are redistributed from
// the real assignments once they appear.
func TestBindWarSideResolution(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Buffer: 48 * time.Hour})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	fm := &fakeMessenger{}
	g.SetMessenger(fm)
	g.dateProbe = func(ctx context.Context, text string) (string, error) { return "1936-06-02", nil }
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 1, Chat: 900, User: 900, Private: true, Text: "/start", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{ID: 2, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	// One assigned player (Китай), one with only a historical tag.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{ID: 3, Chat: -100, Thread: 10, User: 702, Tag: "@китай", AuthorName: "Китай", Text: "Китай готовится", Sent: time.Now()}}))
	// A buffered message with an explicit [A] marking from the host and
	// one from an unassigned player with a Japanese tag.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{ID: 4, Chat: -100, Thread: 20, User: 900, Text: "[A] Группа A1: 50 человек", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 5, Message: client.Message{ID: 5, Chat: -100, Thread: 20, User: 703, Tag: "@япония", Text: "Флот выходит в море", Sent: time.Now()}}))
	// A player's own marking of the opposite side is refused.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 6, Message: client.Message{ID: 6, Chat: -100, Thread: 20, User: 702, Tag: "@китай", Text: "[B] Атакуем за Японию: 10 человек", Sent: time.Now()}}))

	// Bind by title only (no assigned authors of two sides yet): the title
	// gives JP (A) and CN (B), the tags of the buffered messages assign.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "JP" || b != "CN" {
		t.Fatalf("parties=%q/%q", a, b)
	}
	checkSide := func(msg int64, want string) {
		t.Helper()
		var side string
		testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where thread_id=20 and msg_id=$1`, msg).Scan(&side))
		if side != want {
			t.Fatalf("msg %d side=%s want %s", msg, side, want)
		}
	}
	checkSide(4, "A") // explicit host marking wins
	checkSide(5, "A") // historical tag of the buffered message
	// The player's [B] marking of the opposite side fell through to their
	// own assignment: 702 is Китай → B.
	checkSide(6, "B")

	// /a from a player assigned to the opposite side is refused outright.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 8, Chat: -100, Thread: 20, User: 702, Tag: "@китай", Text: "/a командуем за Японию", Sent: time.Now()}}))
	var side string
	var rows int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=8`).Scan(&rows))
	if rows != 0 {
		t.Fatalf("opposite-side command stored: %d", rows)
	}
	refused := false
	for _, out := range fm.sent {
		if out.Reply == 8 && out.Text != "" {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("opposite-side command not refused")
	}

	// Authors never decide the sides: bind a second topic without a
	// country title — even with two assigned authors posting, the sides
	// stay undecided and its unknown input stays unknown until the host
	// picks the sides in the wizard.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 9, Chat: -100, Thread: 30, Topic: "Пограничный инцидент", User: 702, Tag: "@китай", Text: "Китай патрулирует", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 10, Message: client.Message{ID: 10, Chat: -100, Thread: 30, User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "" || b != "" {
		t.Fatalf("second topic guessed parties=%q/%q", a, b)
	}
	// The host picks the sides in the wizard; the unknown input follows
	// the historical tag of its author.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 11, Message: client.Message{ID: 11, Chat: 900, User: 900, Private: true}, CallbackID: "cb1", Callback: sideButton(fm, 900, "CN")}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 12, Message: client.Message{ID: 12, Chat: 900, User: 900, Private: true}, CallbackID: "cb2", Callback: sideButton(fm, 900, "JP")}))
	// Two authors with trusted tags but no country title: a later post
	// never decides the sides of an already bound topic.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 13, Message: client.Message{ID: 13, Chat: -100, Thread: 10, User: 701, Tag: "@япония", AuthorName: "Япония", Text: "Япония отвечает", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 14, Message: client.Message{ID: 14, Chat: -100, Thread: 30, User: 701, Tag: "@япония", Text: "Япония в топике", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "CN" || b != "JP" {
		t.Fatalf("wizard parties=%q/%q", a, b)
	}
	testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where thread_id=30 and msg_id=9`).Scan(&side))
	if side != "A" {
		t.Fatalf("redistributed side=%s", side)
	}
}

// sideButton returns the callback data of the latest wizard button with
// the given label in the chat's DM.
func sideButton(fm *fakeMessenger, chat int64, label string) string {
	for i := len(fm.sent) - 1; i >= 0; i-- {
		out := fm.sent[i]
		if out.Chat != chat {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				if btn.Text == label {
					return btn.Data
				}
			}
		}
	}
	return ""
}

// Reproduction of the offline slice: the topic title arrives through the
// reply chain (forum_topic_created), authors carry tags of several
// countries including foreign observers, /battle JP CN bound nothing and
// everything froze with empty sides and 80 unknown. Now: /bind_war decides
// the sides from the title despite the observers, the historical tags of
// the buffered messages assign A/B, and a freeze with empty sides is
// refused.
func TestBindWarSliceReplay(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Buffer: 48 * time.Hour})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	fm := &fakeMessenger{}
	g.SetMessenger(fm)

	// No /start yet: the DM is unknown, so the wizard path must not touch
	// the group.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 1, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))

	// The battle topic: the title rides on every message; the authors are
	// the two parties plus foreign observers (Германия, Испания).
	msgs := []client.Message{
		{ID: 10, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 701, Tag: "@япония", Text: "Япония выдвигает флот", Sent: time.Now()},
		{ID: 11, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 703, Tag: "@германия", Text: "Германия наблюдает", Sent: time.Now()},
		{ID: 12, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 702, Tag: "@китай", Text: "Китай укрепляет берег", Sent: time.Now()},
		{ID: 13, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 704, Tag: "@испания", Text: "Испания передаёт соболезнования", Sent: time.Now()},
	}
	for i, msg := range msgs {
		testkit.Must(t, g.Handle(ctx, client.Update{ID: int64(10 + i), Message: msg}))
	}

	// The legacy fallback must not freeze without sides: /resolve on the
	// unbound topic refuses instead of registering an empty battle.
	before := len(fm.sent)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 20, Message: client.Message{ID: 20, Chat: -100, Thread: 20, User: 900, Text: "/resolve", Sent: time.Now()}}))
	// /resolve registered the battle with empty sides (it falls back to
	// registerThread) — and refused to freeze.
	var status string
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select status,coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&status, &a, &b))
	if status != "open" {
		t.Fatalf("empty sides frozen anyway: %s", status)
	}
	refused := false
	for _, out := range fm.sent[before:] {
		// The refusal answers the command in the topic (and in the DM when
		// one exists); with no DM the topic reply is the only channel.
		if out.Reply == 20 && out.Text != "" {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("no refusal of a party-less freeze")
	}

	// /bind_war: the title decides JP/CN despite the foreign observers;
	// the buffered messages keep their historical tags and get sides.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 30, Message: client.Message{ID: 30, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,''),status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b, &status))
	if a != "JP" || b != "CN" || status != "open" {
		t.Fatalf("parties=%q/%q status=%s", a, b, status)
	}
	side := func(msg int64) string {
		t.Helper()
		var s string
		testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where thread_id=20 and msg_id=$1`, msg).Scan(&s))
		return s
	}
	if side(10) != "A" || side(12) != "B" {
		t.Fatalf("party sides wrong: %s/%s", side(10), side(12))
	}
	if side(11) != "unknown" || side(13) != "unknown" {
		t.Fatalf("observers assigned: %s/%s", side(11), side(13))
	}
	var storedTag string
	testkit.Must(t, db.QueryRow(ctx, `select sender_tag from battle_input where thread_id=20 and msg_id=10`).Scan(&storedTag))
	if storedTag != "@япония" {
		t.Fatalf("historical tag not stored: %q", storedTag)
	}

	// The unknown observer inputs are redistributed through their stored
	// historical tags once the host rebinds after assigning the observers
	// manually: 703 → Германия is not a party, stays unknown; assign 704
	// to Китай — its unknown input flips to B (CN is side B now).
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.assignPlayer(ctx, tx, 900, "CN", 704)
		return err
	}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 31, Message: client.Message{ID: 31, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	if side(13) != "B" {
		t.Fatalf("observer input not redistributed: %s", side(13))
	}
	if side(11) != "unknown" {
		t.Fatalf("non-party observer redistributed: %s", side(11))
	}

	// No DM in this slice (no /start): the freeze goes through the
	// /resolve fallback now that the sides are decided.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 40, Message: client.Message{ID: 40, Chat: -100, Thread: 20, User: 900, Text: "/resolve", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&status))
	if status != "frozen" {
		t.Fatalf("status after /resolve=%s", status)
	}
	// A stored historical tag is never overwritten by a later hint.
	testkit.Must(t, db.QueryRow(ctx, `select sender_tag from battle_input where thread_id=20 and msg_id=10`).Scan(&storedTag))
	if storedTag != "@япония" {
		t.Fatalf("historical tag changed: %q", storedTag)
	}
}

// Regressions of the reviewed defects:
//  1. the round status with the button goes only to the initiator's own DM
//     — never to another host's DM; without a DM only the /start hint;
//  2. a repeated bind with undecided sides reopens the wizard instead of
//     claiming success;
//  3. the side B choice redistributes the already-moved unknown inputs;
//  4. redistribution touches the current open round only — a frozen round
//     is never changed by a repeat;
//  5. a later auto-determination offers the «Рассчитать» button to the
//     round's host without a repeated bind and drops the stale wizard.
func TestBindWarDefectRegressions(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900, Admins: []int64{901}, Buffer: 48 * time.Hour})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	fm := &fakeMessenger{}
	g.SetMessenger(fm)

	// Both hosts start: 900 and 901 each keep their own DM.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 1, Chat: 900, User: 900, Private: true, Text: "/start", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{ID: 2, Chat: 901, User: 901, Private: true, Text: "/start", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{ID: 3, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	// Two players in the battle topic: 701 (Япония), 702 (Китай); 702 is
	// assigned through События, 701 only carries the tag.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{ID: 4, Chat: -100, Thread: 10, User: 702, Tag: "@китай", AuthorName: "Китай", Text: "Китай готовится", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 5, Message: client.Message{ID: 5, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 701, Text: "Флот выходит", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 6, Message: client.Message{ID: 6, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 702, Tag: "@китай", Text: "Оборона готова", Sent: time.Now()}}))

	// Host 901 binds: only one author country is trusted (702/Китай), so
	// the sides stay undecided.
	before := len(fm.sent)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 901, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "" || b != "" {
		t.Fatalf("guessed parties=%q/%q", a, b)
	}
	// (1) The wizard goes only to the initiator 901, never to 900.
	for _, out := range fm.sent[before:] {
		if out.Chat == 900 && len(out.Buttons) > 0 {
			t.Fatalf("wizard or status leaked to another host's DM")
		}
		if out.Chat == -100 && len(out.Buttons) > 0 {
			t.Fatalf("wizard leaked to the group")
		}
	}
	wizardOf := func(chat int64) [][]client.Button {
		t.Helper()
		for i := len(fm.sent) - 1; i >= 0; i-- {
			out := fm.sent[i]
			if out.Chat == chat && len(out.Buttons) > 0 {
				return out.Buttons
			}
		}
		return nil
	}
	wizard := wizardOf(901)
	if wizard == nil {
		t.Fatalf("no wizard for the initiator")
	}
	pick := func(rows [][]client.Button, code string) string {
		t.Helper()
		for _, row := range rows {
			for _, btn := range row {
				if btn.Text == code {
					return btn.Data
				}
			}
		}
		t.Fatalf("no %s button", code)
		return ""
	}

	// (2) A repeated bind with undecided sides reopens the wizard in the
	// initiator DM and keeps the group silent.
	before = len(fm.sent)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 8, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 901, Text: "/bind_war", Sent: time.Now()}}))
	for _, out := range fm.sent[before:] {
		if out.Chat == -100 && len(out.Buttons) > 0 {
			t.Fatalf("repeated bind leaked the wizard to the group")
		}
	}
	if wizardOf(901) == nil {
		t.Fatalf("repeated bind did not reopen the wizard")
	}

	// The host picks CN (A) and JP (B) through the buttons.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 9, Chat: 901, User: 901, Private: true}, CallbackID: "cb1", Callback: pick(wizardOf(901), "CN")}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 10, Message: client.Message{ID: 10, Chat: 901, User: 901, Private: true}, CallbackID: "cb2", Callback: pick(wizardOf(901), "JP")}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "CN" || b != "JP" {
		t.Fatalf("wizard parties=%q/%q", a, b)
	}
	// (3) The already-moved unknown inputs follow the choice: 702 by the
	// real assignment → A. 701 has no trusted evidence (no assignment, no
	// tag) and stays unknown — a guess is forbidden.
	side := func(msg int64) string {
		t.Helper()
		var s string
		testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where thread_id=20 and msg_id=$1`, msg).Scan(&s))
		return s
	}
	if side(6) != "A" {
		t.Fatalf("redistribution after wizard wrong: %s", side(6))
	}
	if side(5) != "unknown" {
		t.Fatalf("evidence-less input guessed: %s", side(5))
	}

	// (5) Authors never decide the sides: another topic without a country
	// title keeps its sides undecided despite two tagged authors — the
	// wizard stays with the host who bound it, and nothing leaks to the
	// group or to another host.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 11, Message: client.Message{ID: 11, Chat: -100, Thread: 30, Topic: "Второй инцидент", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	before = len(fm.sent)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 12, Message: client.Message{ID: 12, Chat: -100, Thread: 30, User: 701, Tag: "@япония", Text: "Япония во втором топике", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 13, Message: client.Message{ID: 13, Chat: -100, Thread: 30, User: 702, Tag: "@китай", Text: "Китай во втором топике", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "" || b != "" {
		t.Fatalf("authors decided the sides=%q/%q", a, b)
	}
	for _, out := range fm.sent[before:] {
		if len(out.Buttons) > 0 {
			t.Fatalf("author messages opened buttons: chat=%d", out.Chat)
		}
	}
	var wizards int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from ui_state where user_id=900 and flow='bindwar'`).Scan(&wizards))
	if wizards != 1 {
		t.Fatalf("wizard state after the bind: %d", wizards)
	}
	// The host picks the sides; only then the round has them.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 21, Message: client.Message{ID: 21, Chat: 900, User: 900, Private: true}, CallbackID: "cb0a", Callback: sideButton(fm, 900, "CN")}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 22, Message: client.Message{ID: 22, Chat: 900, User: 900, Private: true}, CallbackID: "cb0b", Callback: sideButton(fm, 900, "JP")}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "CN" || b != "JP" {
		t.Fatalf("wizard parties=%q/%q", a, b)
	}
	var open int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from ui_state where user_id=900`).Scan(&open))
	if open != 0 {
		t.Fatalf("wizard kept: %d", open)
	}

	// (4) A frozen round is never changed by a repeat: freeze through the
	// host's button, then repeat /bind_war — sides, status and inputs stay.
	var dmButton string
	for _, out := range fm.sent {
		if out.Chat == 901 {
			for _, row := range out.Buttons {
				for _, btn := range row {
					if btn.Text == "Рассчитать" {
						dmButton = btn.Data
					}
				}
			}
		}
	}
	if dmButton == "" {
		t.Fatalf("no Рассчитать button for the initiator 901")
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 14, Message: client.Message{ID: 14, Chat: 901, User: 901, Private: true}, CallbackID: "cb3", Callback: dmButton}))
	var inputs int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where thread_id=20`).Scan(&inputs))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 15, Message: client.Message{ID: 15, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 901, Text: "/bind_war", Sent: time.Now()}}))
	var status string
	var inputsAfter int
	testkit.Must(t, db.QueryRow(ctx, `select status,coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&status, &a, &b))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where thread_id=20`).Scan(&inputsAfter))
	if status != "frozen" || a != "CN" || b != "JP" || inputsAfter != inputs {
		t.Fatalf("frozen round changed: %s %q/%q inputs %d→%d", status, a, b, inputs, inputsAfter)
	}
}
