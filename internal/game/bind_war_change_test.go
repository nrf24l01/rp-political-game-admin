//go:build integration

package game

import (
	"strings"
	"testing"
	"time"

	pgx "github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// The «Изменить стороны» button in the host's private status re-sides an
// open round: it re-checks the rights and the round, redistributes the
// unknown inputs, never touches the explicit assignments and never opens
// for a frozen round. A repeated /bind_war keeps the manual choice, and
// the sides follow the actual topic title («США против СССР»), including
// catalog names and aliases.
func TestBindWarChangeSidesAndNames(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB

	// A catalog entry created by the host, resolvable by an alias. The
	// code comes from the catalog itself, the alias rides on it. США and
	// СССР are created too, so the side wizard offers them.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		code, err := g.repo.UpsertTitle(ctx, tx, "Атлантия", false)
		if err != nil {
			return err
		}
		if err := g.repo.AddAlias(ctx, tx, code, "Атлантида"); err != nil {
			return err
		}
		if err := g.repo.UpsertTitleCode(ctx, tx, "US", "США", true); err != nil {
			return err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "US", "США"); err != nil {
			return err
		}
		if err := g.repo.UpsertTitleCode(ctx, tx, "SU", "СССР", true); err != nil {
			return err
		}
		return g.repo.EnsureCountryRow(ctx, tx, "SU", "СССР")
	}))

	// Bind by the actual title «США против СССР»: mention order — US is
	// side A, SU is side B; neither tags nor authors decide.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 105, Message: client.Message{ID: 105, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != "SU" {
		t.Fatalf("title parties=%q/%q", a, b)
	}
	// The private status of the first bind carries both «Рассчитать» and
	// «Изменить стороны» for the open round.
	var resolve, change string
	for _, out := range fm.sent {
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				switch btn.Text {
				case "Рассчитать":
					resolve = btn.Data
				case "Изменить стороны":
					change = btn.Data
				}
			}
		}
	}
	if resolve == "" || change == "" {
		t.Fatalf("status buttons missing: resolve=%q change=%q", resolve, change)
	}

	// Bind a second topic from a host-created catalog name. The title is
	// the alias spelling; the sides keep the mention order.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 106, Message: client.Message{ID: 106, Chat: -100, Thread: 30, Topic: "Атлантида против Китая", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(b.party_a,''),coalesce(b.party_b,'') from battle b join country_title ct on ct.code=b.party_a where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if b != "CN" || a == "" || a == "CN" {
		t.Fatalf("catalog alias parties=%q/%q", a, b)
	}

	// Press «Изменить стороны»: the wizard reopens in the DM.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 107, Message: client.Message{ID: 107, Chat: 900, User: 900, Private: true}, CallbackID: "cb1", Callback: change}))
	pick := func(text string) string {
		t.Helper()
		for i := len(fm.sent) - 1; i >= 0; i-- {
			out := fm.sent[i]
			if out.Chat != 900 || len(out.Buttons) == 0 {
				continue
			}
			for _, row := range out.Buttons {
				for _, btn := range row {
					if btn.Text == text {
						return btn.Data
					}
				}
			}
		}
		t.Fatalf("no %s button", text)
		return ""
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 108, Message: client.Message{ID: 108, Chat: 900, User: 900, Private: true}, CallbackID: "cb2", Callback: pick("SU")}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 109, Message: client.Message{ID: 109, Chat: 900, User: 900, Private: true}, CallbackID: "cb3", Callback: pick("US")}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "SU" || b != "US" {
		t.Fatalf("changed parties=%q/%q", a, b)
	}
	// The wizard closed.
	var wizards int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from ui_state where user_id=900 and flow='bindwar'`).Scan(&wizards))
	if wizards != 0 {
		t.Fatalf("wizard kept after the change: %d", wizards)
	}

	// A repeated /bind_war does not wipe the manual choice, even though
	// the title would decide otherwise.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 110, Message: client.Message{ID: 110, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "SU" || b != "US" {
		t.Fatalf("repeat wiped the manual choice: %q/%q", a, b)
	}
	// The repeat re-issued the private status: a fresh single-use change
	// token comes with it.
	change2 := ""
	for _, out := range fm.sent {
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				if btn.Text == "Изменить стороны" {
					change2 = btn.Data
				}
			}
		}
	}
	if change2 == "" || change2 == change {
		t.Fatalf("no fresh change button after the repeat: %q", change2)
	}
	change = change2

	// Freeze through the host button; then the «Изменить стороны» button
	// disappears from the status and a stale press is refused: a frozen
	// round is never re-sided.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 111, Message: client.Message{ID: 111, Chat: 900, User: 900, Private: true}, CallbackID: "cb4", Callback: resolve}))
	var status string
	testkit.Must(t, db.QueryRow(ctx, `select status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&status))
	if status != "frozen" {
		t.Fatalf("freeze failed: %s", status)
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 112, Message: client.Message{ID: 112, Chat: 900, User: 900, Private: true}, CallbackID: "cb5", Callback: change}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,''),status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b, &status))
	if a != "SU" || b != "US" || status != "frozen" {
		t.Fatalf("frozen round re-sided: %q/%q %s", a, b, status)
	}
	refused := false
	for _, out := range fm.sent {
		if out.Chat == 900 && strings.Contains(out.Text, "Стороны закрытого раунда не меняются") {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("frozen press not refused")
	}
}

// The actual topic name is kept from the Telegram service updates: a
// created topic stores its name, a renamed topic updates it — and the
// next /bind_war binds by the new name, not the old one.
func TestTopicNameFromServiceUpdate(t *testing.T) {
	g, _, ctx := bindWarFixture(t)
	db := g.DB

	// forum_topic_created: the name arrives with the topic id.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 205, Message: client.Message{ID: 205, Chat: -100, Thread: 40, Service: true, Topic: "Пограничный конфликт", Sent: time.Now()}}))
	var name string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		name, _ = g.repo.ThreadTitle(ctx, tx, 40)
		return nil
	}))
	if name != "Пограничный конфликт" {
		t.Fatalf("created topic name=%q", name)
	}

	// forum_topic_edited: the rename overwrites the stored name.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 206, Message: client.Message{ID: 206, Chat: -100, Thread: 40, Service: true, Topic: "США против СССР", TopicRenamed: true, Sent: time.Now()}}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		name, _ = g.repo.ThreadTitle(ctx, tx, 40)
		return nil
	}))
	if name != "США против СССР" {
		t.Fatalf("renamed topic name=%q", name)
	}

	// A stale forum_topic_created name riding on the reply chain of a
	// later message never clobbers the rename.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 209, Message: client.Message{ID: 209, Chat: -100, Thread: 40, Service: true, Topic: "Пограничный конфликт", Sent: time.Now()}}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		name, _ = g.repo.ThreadTitle(ctx, tx, 40)
		return nil
	}))
	if name != "США против СССР" {
		t.Fatalf("stale created name overwrote the rename: %q", name)
	}

	// A service message of a foreign chat never writes a thread name.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 210, Message: client.Message{ID: 210, Chat: -200, Thread: 50, Service: true, Topic: "Чужой топик", TopicRenamed: true, Sent: time.Now()}}))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		name, _ = g.repo.ThreadTitle(ctx, tx, 50)
		return nil
	}))
	if name != "" {
		t.Fatalf("foreign chat wrote a thread name: %q", name)
	}

	// /bind_war binds by the stored (renamed) name: the stale created
	// name riding on the message changes nothing.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 207, Message: client.Message{ID: 207, Chat: -100, Thread: 40, Topic: "Пограничный конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=40 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != "SU" {
		t.Fatalf("parties by the renamed title=%q/%q", a, b)
	}
}

// A side change re-sides the whole open round: previously auto-
// distributed inputs follow the new parties, the host's explicit markings
// and the admin вводные stay. The confirmation shows the new sides, and a
// change button of an old round is refused once a newer round is open.
func TestBindWarChangeResidesRound(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.UpsertTitleCode(ctx, tx, "US", "США", true); err != nil {
			return err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "US", "США"); err != nil {
			return err
		}
		if err := g.repo.UpsertTitleCode(ctx, tx, "SU", "СССР", true); err != nil {
			return err
		}
		return g.repo.EnsureCountryRow(ctx, tx, "SU", "СССР")
	}))
	// 703 belongs to США, 704 to СССР (fresh authors, no prior tag
	// bindings from the fixture).
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.assignPlayer(ctx, tx, 900, "US", 703)
		if err != nil {
			return err
		}
		_, err = g.assignPlayer(ctx, tx, 900, "SU", 704)
		return err
	}))

	// Bind by the title: US=A, SU=B.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 105, Message: client.Message{ID: 105, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != "SU" {
		t.Fatalf("title parties=%q/%q", a, b)
	}
	// Inputs: two auto-distributed (by the real assignments) and one
	// explicit host marking.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 106, Message: client.Message{ID: 106, Chat: -100, Thread: 20, Topic: "США против СССР", User: 703, Text: "Наступление готово", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 107, Message: client.Message{ID: 107, Chat: -100, Thread: 20, Topic: "США против СССР", User: 704, Text: "Оборона готова", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 108, Message: client.Message{ID: 108, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "/a Резерв введён: 50 человек", Sent: time.Now()}}))
	side := func(msg int64) string {
		t.Helper()
		var s string
		var ex bool
		testkit.Must(t, db.QueryRow(ctx, `select side,explicit_side from battle_input where thread_id=20 and msg_id=$1`, msg).Scan(&s, &ex))
		if msg == 108 && !ex {
			t.Fatalf("host marking not explicit")
		}
		return s
	}
	if side(106) != "A" || side(107) != "B" || side(108) != "A" {
		t.Fatalf("initial sides wrong: %s %s %s", side(106), side(107), side(108))
	}

	// The private status of the round: both buttons.
	var resolve, change string
	for _, out := range fm.sent {
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				switch btn.Text {
				case "Рассчитать":
					resolve = btn.Data
				case "Изменить стороны":
					change = btn.Data
				}
			}
		}
	}
	if resolve == "" || change == "" {
		t.Fatalf("status buttons missing")
	}

	// Swap the sides: SU=A, US=B.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 109, Message: client.Message{ID: 109, Chat: 900, User: 900, Private: true}, CallbackID: "cb1", Callback: change}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 110, Message: client.Message{ID: 110, Chat: 900, User: 900, Private: true}, CallbackID: "cb2", Callback: sideButton(fm, 900, "SU")}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 111, Message: client.Message{ID: 111, Chat: 900, User: 900, Private: true}, CallbackID: "cb3", Callback: sideButton(fm, 900, "US")}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "SU" || b != "US" {
		t.Fatalf("changed parties=%q/%q", a, b)
	}
	// The auto inputs flipped with the parties; the explicit marking and
	// the admin вводная stayed.
	if side(106) != "B" || side(107) != "A" {
		t.Fatalf("auto sides not re-distributed: %s %s", side(106), side(107))
	}
	if side(108) != "A" {
		t.Fatalf("explicit marking moved: %s", side(108))
	}
	// The confirmation showed the new sides.
	shown := false
	for _, out := range fm.sent {
		if out.Chat == 900 && strings.Contains(out.Text, "SU против US") {
			shown = true
		}
	}
	if !shown {
		t.Fatalf("confirmation did not show the new sides")
	}

	// Freeze the round, open the next one: the round-1 change button is
	// refused — the newer open round never accepts a stale button.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 112, Message: client.Message{ID: 112, Chat: 900, User: 900, Private: true}, CallbackID: "cb4", Callback: resolve}))
	var nextRound string
	for i := len(fm.sent) - 1; i >= 0 && nextRound == ""; i-- {
		out := fm.sent[i]
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				if btn.Text == "Новый раунд" {
					nextRound = btn.Data
				}
			}
		}
	}
	if nextRound == "" {
		t.Fatalf("no Новый раунд button after the freeze")
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 113, Message: client.Message{ID: 113, Chat: 900, User: 900, Private: true}, CallbackID: "cb5", Callback: nextRound}))
	var round int64
	var status string
	testkit.Must(t, db.QueryRow(ctx, `select round_no,status from battle where game_id=1 and thread_id=20 order by round_no desc limit 1`).Scan(&round, &status))
	if round != 2 || status != "open" {
		t.Fatalf("next round: %d %s", round, status)
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 114, Message: client.Message{ID: 114, Chat: 900, User: 900, Private: true}, CallbackID: "cb6", Callback: change}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=2`).Scan(&a, &b))
	if a != "SU" || b != "US" {
		t.Fatalf("stale button re-sided the new round: %q/%q", a, b)
	}
	var wizards int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from ui_state where user_id=900 and flow='bindwar'`).Scan(&wizards))
	if wizards != 0 {
		t.Fatalf("stale press opened a wizard: %d", wizards)
	}
}

// A multi-word catalog title or alias binds from the topic title as a
// phrase; the words alone never do.
func TestBindWarMultiWordCatalogName(t *testing.T) {
	g, _, ctx := bindWarFixture(t)
	db := g.DB

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		code, err := g.repo.UpsertTitle(ctx, tx, "Новая Атлантия", false)
		if err != nil {
			return err
		}
		return g.repo.AddAlias(ctx, tx, code, "Новая Атлантида")
	}))

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 105, Message: client.Message{ID: 105, Chat: -100, Thread: 20, Topic: "Новая Атлантида против Китая", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(b.party_a,''),coalesce(b.party_b,'') from battle b join country_title ct on ct.code=b.party_a where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if b != "CN" || a == "" || a == "CN" {
		t.Fatalf("multi-word parties=%q/%q", a, b)
	}

	// The words of the phrase alone never bind the country.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 106, Message: client.Message{ID: 106, Chat: -100, Thread: 30, Topic: "Новая против Китая", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=30 and round_no=1`).Scan(&a, &b))
	if a != "" || b != "" {
		t.Fatalf("phrase word bound alone: %q/%q", a, b)
	}
}

// Review-blocker regressions:
//  1. A side the system resolved automatically (the author's real
//     assignment) is never explicit — even for a host. Only a typed
//     [A]/[B] or /a, /b marking survives a side change.
//  2. [A]/[B] typed after the bind are parsed like the buffered replay,
//     not stored as one unknown blob.
//  3. A repeated /bind_war on an already bound open topic without sides
//     fills them from the title.
func TestBindWarReviewRegressions(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB
	var change string

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.UpsertTitleCode(ctx, tx, "US", "США", true); err != nil {
			return err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "US", "США"); err != nil {
			return err
		}
		if err := g.repo.UpsertTitleCode(ctx, tx, "SU", "СССР", true); err != nil {
			return err
		}
		return g.repo.EnsureCountryRow(ctx, tx, "SU", "СССР")
	}))
	// Bind by the title first: US=A, SU=B. The assignment follows the
	// bind, so the sides already exist when the host posts.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 405, Message: client.Message{ID: 405, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != "SU" {
		t.Fatalf("title parties=%q/%q", a, b)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.assignPlayer(ctx, tx, 900, "US", 703)
		if err != nil {
			return err
		}
		_, err = g.assignPlayer(ctx, tx, 900, "SU", 704)
		return err
	}))

	// The assignment bumped the config revision: the status is re-sent
	// with fresh tokens (the stale buttons of the old revision are
	// refused by design).
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 411, Message: client.Message{ID: 411, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	change = ""
	for _, out := range fm.sent {
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				if btn.Text == "Изменить стороны" {
					change = btn.Data
				}
			}
		}
	}
	if change == "" {
		t.Fatalf("no fresh change button after the re-bind")
	}

	// (1) An assigned player posts without a marking: the side resolves
	// through the assignment, but it is NOT explicit — a side change must
	// move it.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 406, Message: client.Message{ID: 406, Chat: -100, Thread: 20, Topic: "США против СССР", User: 703, Text: "Готовим наступление", Sent: time.Now()}}))
	// (2) The host posts with an explicit [B] marking after the bind: it
	// is parsed (the prefix stays out of the body) and explicit. Only a
	// host's typed marking is explicit — a player's [A]/[B] never is.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 407, Message: client.Message{ID: 407, Chat: -100, Thread: 20, Topic: "США против СССР", User: 900, Text: "[B] Резерв: 30 человек", Sent: time.Now()}}))
	var side, body string
	var ex bool
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where thread_id=20 and msg_id=406`).Scan(&n))
	if n == 0 {
		t.Fatalf("input 406 not stored")
	}
	testkit.Must(t, db.QueryRow(ctx, `select side,explicit_side,body from battle_input where thread_id=20 and msg_id=406 order by rev desc, part_no limit 1`).Scan(&side, &ex, &body))
	if side != "A" || ex {
		t.Fatalf("auto host input: side=%s explicit=%v", side, ex)
	}
	testkit.Must(t, db.QueryRow(ctx, `select side,explicit_side,body from battle_input where thread_id=20 and msg_id=407`).Scan(&side, &ex, &body))
	if side != "B" || !ex {
		t.Fatalf("marked host input: side=%s explicit=%v", side, ex)
	}
	if body != "Резерв: 30 человек" {
		t.Fatalf("marker not parsed out of the body: %q", body)
	}

	// Swap the sides through the wizard: the auto input follows, the
	// explicit marking stays.
	for _, out := range fm.sent {
		if out.Chat != 900 {
			continue
		}
		for _, row := range out.Buttons {
			for _, btn := range row {
				if btn.Text == "Изменить стороны" {
					change = btn.Data
				}
			}
		}
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 408, Message: client.Message{ID: 408, Chat: 900, User: 900, Private: true}, CallbackID: "cb1", Callback: change}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 409, Message: client.Message{ID: 409, Chat: 900, User: 900, Private: true}, CallbackID: "cb2", Callback: sideButton(fm, 900, "SU")}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 410, Message: client.Message{ID: 410, Chat: 900, User: 900, Private: true}, CallbackID: "cb3", Callback: sideButton(fm, 900, "US")}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "SU" || b != "US" {
		t.Fatalf("wizard did not swap: %q/%q", a, b)
	}
	testkit.Must(t, db.QueryRow(ctx, `select side,explicit_side from battle_input where thread_id=20 and msg_id=406 order by rev desc, part_no limit 1`).Scan(&side, &ex))
	if side != "B" || ex {
		var rows int
		testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where thread_id=20 and msg_id=406`).Scan(&rows))
		var sides string
		testkit.Must(t, db.QueryRow(ctx, `select string_agg(side||'/'||explicit_side::text,', ') from battle_input where thread_id=20 and msg_id=406`).Scan(&sides))
		t.Fatalf("auto input after the change: side=%s explicit=%v rows=%d [%s]", side, ex, rows, sides)
	}
	testkit.Must(t, db.QueryRow(ctx, `select side,explicit_side from battle_input where thread_id=20 and msg_id=407`).Scan(&side, &ex))
	if side != "B" || !ex {
		t.Fatalf("explicit input after the change: side=%s explicit=%v", side, ex)
	}
}

// A repeated /bind_war on an already bound open topic without sides fills
// them from the title (renamed or not) and redistributes the inputs.
func TestBindWarRepeatFillsMissingSides(t *testing.T) {
	g, _, ctx := bindWarFixture(t)
	db := g.DB

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.UpsertTitleCode(ctx, tx, "US", "США", true); err != nil {
			return err
		}
		return g.repo.EnsureCountryRow(ctx, tx, "US", "США")
	}))

	// Bind an ambiguous title: no sides.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 505, Message: client.Message{ID: 505, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "" || b != "" {
		t.Fatalf("ambiguous bind=%q/%q", a, b)
	}
	// The host renames the topic; the rename arrives as a service update.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 506, Message: client.Message{ID: 506, Chat: -100, Thread: 20, Service: true, Topic: "США против СССР", TopicRenamed: true, Sent: time.Now()}}))
	// The repeated bind fills the sides from the current name.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 507, Message: client.Message{ID: 507, Chat: -100, Thread: 20, Topic: "Пограничный инцидент", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != "SU" {
		t.Fatalf("repeat fill=%q/%q", a, b)
	}
}

// The mention order across the phrase pass and the token pass on a
// Cyrillic title: «Пограничный конфликт США — Новая Атлантия» binds US as
// A and the multi-word catalog entry as B, never the reverse (byte vs
// rune offsets).
func TestBindWarMentionOrderMixedPasses(t *testing.T) {
	g, _, ctx := bindWarFixture(t)
	db := g.DB
	var atl string

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.UpsertTitleCode(ctx, tx, "US", "США", true); err != nil {
			return err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "US", "США"); err != nil {
			return err
		}
		code, err := g.repo.UpsertTitle(ctx, tx, "Новая Атлантия", false)
		if err != nil {
			return err
		}
		atl = code
		return g.repo.EnsureCountryRow(ctx, tx, code, "Новая Атлантия")
	}))

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 605, Message: client.Message{ID: 605, Chat: -100, Thread: 20, Topic: "Пограничный конфликт США — Новая Атлантия", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != atl {
		t.Fatalf("mixed-pass order=%q/%q want US/%s", a, b, atl)
	}
}

// Russian mentions follow the RU-or-SU catalog preference: with SU in the
// catalog and RU deliberately absent, «русский», «русско-» and
// «российский» resolve to SU, and the mention order decides A and B both
// ways («Русско-американский спор» and the reverse «американо-русский
// конфликт»).
func TestBindWarRussianMentionsResolveSUWithoutRU(t *testing.T) {
	g, _, ctx := bindWarFixture(t)
	db := g.DB

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.UpsertTitleCode(ctx, tx, "SU", "СССР", true); err != nil {
			return err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "SU", "СССР"); err != nil {
			return err
		}
		if err := g.repo.UpsertTitleCode(ctx, tx, "US", "США", true); err != nil {
			return err
		}
		return g.repo.EnsureCountryRow(ctx, tx, "US", "США")
	}))

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 705, Message: client.Message{ID: 705, Chat: -100, Thread: 60, Topic: "Русско-американский спор", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=60 and round_no=1`).Scan(&a, &b))
	if a != "SU" || b != "US" {
		t.Fatalf("русский parties=%q/%q want SU/US", a, b)
	}

	// The reverse mention order reverses the sides.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 706, Message: client.Message{ID: 706, Chat: -100, Thread: 61, Topic: "Американо-русский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=61 and round_no=1`).Scan(&a, &b))
	if a != "US" || b != "SU" {
		t.Fatalf("американо-русский parties=%q/%q want US/SU", a, b)
	}
}

// A multi-word catalog title whose words are country names is never
// re-parsed token by token: «Новая Россия против Китая» binds the catalog
// entry and China, not the entry plus a second Russia mention.
func TestBindWarMultiWordTitleNotReparsed(t *testing.T) {
	g, _, ctx := bindWarFixture(t)
	db := g.DB

	var code string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		var err error
		code, err = g.repo.UpsertTitle(ctx, tx, "Новая Россия", false)
		if err != nil {
			return err
		}
		if err := g.repo.UpsertTitleCode(ctx, tx, "SU", "СССР", true); err != nil {
			return err
		}
		return g.repo.EnsureCountryRow(ctx, tx, "SU", "СССР")
	}))

	testkit.Must(t, g.Handle(ctx, client.Update{ID: 715, Message: client.Message{ID: 715, Chat: -100, Thread: 62, Topic: "Новая Россия против Китая", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var a, b string
	testkit.Must(t, db.QueryRow(ctx, `select coalesce(party_a,''),coalesce(party_b,'') from battle where game_id=1 and thread_id=62 and round_no=1`).Scan(&a, &b))
	if a != code || b != "CN" {
		t.Fatalf("multi-word Russia parties=%q/%q want %s/CN", a, b, code)
	}
}

// The dictionary stays authoritative for the out-of-title resolvers: a
// player binding the tag «Россия» is RU, exactly as the dictionary maps
// it — the contextual RU-or-SU preference applies to topic titles only.
func TestTagRussiaResolvesRU(t *testing.T) {
	// RU is deliberately not in the catalog: the title resolver would
	// fall back to SU, the dictionary must keep RU.
	if got, ok := battles.DictionaryCountry("Россия"); !ok || got != "RU" {
		t.Fatalf("dictionary Россия=%q ok=%v want RU", got, ok)
	}
	if got, ok := battles.DictionaryCountry("russia"); !ok || got != "RU" {
		t.Fatalf("dictionary russia=%q ok=%v want RU", got, ok)
	}
}
