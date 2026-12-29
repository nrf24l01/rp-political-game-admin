//go:build integration

package game

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// warFixture counts every date-probe call: nothing but accepted intake and
// an authorized bind may reach the model.
func warFixture(t *testing.T, day string) (*Game, *fakeMessenger, *int, context.Context) {
	t.Helper()
	g, _, ctx := bindWarFixture(t)
	calls := 0
	base := g.dateProbe
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		calls++
		return base(ctx, text)
	}
	fm := g.Messenger.(*fakeMessenger)
	return g, fm, &calls, ctx
}

type pgxLike = pgx.Tx

// TestWarBufferBecomesDatedEvents proves: /bind_war turns the private
// buffer into dated chronicle events linked to the conflict exactly once,
// the вводные keep their sides, the buffer is drained and the calendar
// follows the accepted dates.
func TestWarBufferBecomesDatedEvents(t *testing.T) {
	g, _, _, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	for _, msg := range []int64{5, 6} {
		var n int
		testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=$1 and dated`, msg).Scan(&n))
		if n != 1 {
			t.Fatalf("msg %d revisions=%d", msg, n)
		}
		var threads int
		testkit.Must(t, db.QueryRow(ctx, `select count(*) from war_post where msg_id=$1 and thread_id=20`, msg).Scan(&threads))
		if threads != 1 {
			t.Fatalf("msg %d links=%d", msg, threads)
		}
	}
	var buffered int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from thread_buffer where thread_id=20`).Scan(&buffered))
	if buffered != 0 {
		t.Fatalf("buffer not drained: %d", buffered)
	}
	var day string
	testkit.Must(t, db.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day))
	if day != "1936-06-02" {
		t.Fatalf("calendar=%q", day)
	}
}

// TestWarBufferWithoutDateStays proves: nothing without a verified date is
// ever written, and a message whose probe failed is not lost — it stays in
// the private buffer and the next authorized bind retries it.
func TestWarBufferWithoutDateStays(t *testing.T) {
	g, _ := setup(t)
	ctx := context.Background()
	db := g.DB
	// Host + events branch.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 1, Message: client.Message{ID: 1, Chat: 900, User: 900, Private: true, Text: "/start", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{ID: 2, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: time.Now()}}))
	// Private chatter in an unbound conflict topic: nothing is probed yet.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{ID: 3, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 701, Text: "Готовим наступление", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{ID: 4, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 702, Text: "Оборона готова", Sent: time.Now()}}))
	var revisions int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision`).Scan(&revisions))
	if revisions != 0 {
		t.Fatalf("pre-bind buffer recorded: %d", revisions)
	}
	// First probe fails, the second one succeeds. Without an authorized
	// bind nothing reaches the probe at all.
	queue := []error{errors.New("provider_unavailable")}
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		if len(queue) > 0 {
			err := queue[0]
			queue = queue[1:]
			if err != nil {
				return "", err
			}
		}
		return "1936-06-03", nil
	}
	// A fresh messenger captures the bind: the buffered probe failure must
	// be answered with the retry-by-edit request in reply to the buffered
	// original.
	fm := &fakeMessenger{}
	g.SetMessenger(fm)
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 5, Message: client.Message{ID: 5, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	var providerReplied bool
	for _, out := range fm.sent {
		if out.Reply != 0 && out.Text == eventDateProviderReply {
			providerReplied = true
		}
	}
	if !providerReplied {
		t.Fatalf("no provider-failure reply on buffered bind: %+v", fm.sent)
	}
	var links int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from war_post where thread_id=20`).Scan(&links))
	if links != 1 {
		t.Fatalf("links after failed probe=%d", links)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id in (3,4)`).Scan(&revisions))
	if revisions != 1 {
		t.Fatalf("failed probe recorded: %d", revisions)
	}
	var buffered int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from thread_buffer where thread_id=20`).Scan(&buffered))
	if buffered != 1 {
		t.Fatalf("failed message lost: %d", buffered)
	}
	// The next authorized bind retries the failed message and accepts it.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 6, Message: client.Message{ID: 6, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from war_post where thread_id=20`).Scan(&links))
	if links != 2 {
		t.Fatalf("retried links=%d", links)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from thread_buffer where thread_id=20`).Scan(&buffered))
	if buffered != 0 {
		t.Fatalf("retry left buffer: %d", buffered)
	}
}

// TestWarLivePostDatedLinked proves the live intake of a bound conflict: a
// post becomes one dated event, one link and one вводная; an edit of the
// same message updates the event without a second link.
func TestWarLivePostDatedLinked(t *testing.T) {
	g, _, calls, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	before := *calls
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Флот вышел в море. 3 июня 1936 г.", Sent: time.Now()}}))
	if *calls != before+1 {
		t.Fatalf("probe calls=%d", *calls-before)
	}
	var revs int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=10 and dated and game_day='1936-06-02'`).Scan(&revs))
	if revs != 1 {
		t.Fatalf("revisions=%d", revs)
	}
	var threads int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from war_post where msg_id=10 and thread_id=20`).Scan(&threads))
	if threads != 1 {
		t.Fatalf("links=%d", threads)
	}
	var sides int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=10 and side='A'`).Scan(&sides))
	if sides != 1 {
		t.Fatalf("вводная sides=%d", sides)
	}
	// The edit is one event: a new revision, still one link, and the date
	// component is asked again for the edited text. The вводная is
	// rewritten: the same message keeps one side assignment, the newer
	// revision replaces the stored side, no duplicates.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Флот вышел в море и вернулся. 5 июня 1936 г.", Sent: time.Now(), Edited: time.Now()}}))
	if *calls != before+2 {
		t.Fatalf("edit probe calls=%d", *calls-before)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=10`).Scan(&revs))
	if revs != 2 {
		t.Fatalf("edited revisions=%d", revs)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from war_post where msg_id=10`).Scan(&threads))
	if threads != 1 {
		t.Fatalf("edited links=%d", threads)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(distinct part_no) from battle_input where msg_id=10`).Scan(&sides))
	if sides != 1 {
		t.Fatalf("edited вводная parts=%d", sides)
	}
	// The newest revision of the вводная supersedes the older one: exactly
	// one current side row for the part.
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input i where msg_id=10
		and rev=(select max(rev) from battle_input where msg_id=10 and part_no=i.part_no)`).Scan(&sides))
	if sides != 1 {
		t.Fatalf("edited вводная current rows=%d", sides)
	}
	// A redelivery of the same message never writes again.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Флот вышел в море и вернулся. 5 июня 1936 г.", Sent: time.Now()}}))
	if *calls != before+2 {
		t.Fatalf("duplicate probed again")
	}
}

// TestWarLivePostMissingDate proves the exact existing refusal for a war
// topic post without a usable date: the fixed reply, no record at all — no
// event, no link, no вводная — and a retry by edit is accepted.
func TestWarLivePostMissingDate(t *testing.T) {
	g, fm, ctx := bindWarFixture(t)
	db := g.DB
	missing := true
	base := g.dateProbe
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		if missing {
			return "", nil
		}
		return base(ctx, text)
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// The refusal is only for the live post; the buffered bind probes are
	// counted separately by the calls guard below.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Просто сообщение без даты", Sent: time.Now()}}))
	if len(fm.sent) == 0 {
		t.Fatalf("no refusal reply")
	}
	out := fm.sent[len(fm.sent)-1]
	if out.Reply != 10 || out.Text != eventDateMissingReply {
		t.Fatalf("refusal wrong: %+v", out)
	}
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=10`).Scan(&n))
	if n != 0 {
		t.Fatalf("record without a date: %d", n)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from war_post where msg_id=10`).Scan(&n))
	if n != 0 {
		t.Fatalf("link without a date: %d", n)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=10`).Scan(&n))
	if n != 0 {
		t.Fatalf("вводная without a date: %d", n)
	}
	// The corrected edit is probed again and accepted normally.
	missing = false
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Теперь с датой. 3 июня 1936 г.", Sent: time.Now(), Edited: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=10 and dated`).Scan(&n))
	if n != 1 {
		t.Fatalf("edited post not accepted: %d", n)
	}
}

// TestWarHostPlaysLikeCountry proves: the host's post in a bound conflict
// is a player post, never an arbiter decision; a third country stays part
// of the history but never commands a side.
func TestWarHostPlaysLikeCountry(t *testing.T) {
	g, _, _, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	// The host plays Япония: assigned like any player.
	testkit.Must(t, g.transaction(ctx, func(tx pgxLike) error {
		_, err := g.assignPlayer(ctx, tx, 900, "JP", 900)
		return err
	}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// The host's own вводная in the topic: an ordinary player post.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 900, Text: "Ставка приказывает наступать", Sent: time.Now()}}))
	var side string
	testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where msg_id=10`).Scan(&side))
	if side != "A" {
		t.Fatalf("host side=%s", side)
	}
	// A third country: its messages stay part of history, never commands.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 11, Chat: -100, Thread: 20, User: 705, Tag: "@испания", Text: "Испания наблюдает за конфликтом", Sent: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select side from battle_input where msg_id=11`).Scan(&side))
	if side != "unknown" {
		t.Fatalf("third country side=%s", side)
	}
	var n int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=11`).Scan(&n))
	if n != 1 {
		t.Fatalf("third country not in history: %d", n)
	}
}

// TestWarTwoPartsOneRevision proves: both [A]/[B] parts of one host message
// share one battle_input revision (the snapshot keeps every part, not only
// the last one), an edit of the message opens a new revision whose latest
// state stays one part, and a repeated identical edit neither opens a
// revision nor rewrites the вводная.
func TestWarTwoPartsOneRevision(t *testing.T) {
	g, _, _, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// The host's two-part вводная: the typed [A]/[B] marking of the host
	// is explicit, both parts land in one revision.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 12, Chat: -100, Thread: 20, User: 900, Text: "[A] Приказ наступать [B] Приказ обороняться", Sent: time.Now()}}))
	var parts, revs int
	testkit.Must(t, db.QueryRow(ctx, `select count(*),count(distinct rev) from battle_input where msg_id=12`).Scan(&parts, &revs))
	if parts != 2 || revs != 1 {
		t.Fatalf("two-part вводная: parts=%d revs=%d", parts, revs)
	}
	// The edit is a new revision with a single part; the latest revision
	// keeps exactly that one part.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 12, Chat: -100, Thread: 20, User: 900, Text: "Единый приказ наступать", Sent: time.Now(), Edited: time.Now()}}))
	testkit.Must(t, db.QueryRow(ctx, `select count(distinct rev) from battle_input where msg_id=12`).Scan(&revs))
	if revs != 2 {
		t.Fatalf("edited revisions=%d", revs)
	}
	var latest int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=12
		and rev=(select max(rev) from battle_input where msg_id=12)`).Scan(&latest))
	if latest != 1 {
		t.Fatalf("edited latest parts=%d", latest)
	}
	var prevs int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=12`).Scan(&prevs))
	// The same edit repeated changes nothing: no new revision, the вводная
	// of the standing revision is not rewritten.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 10, Message: client.Message{ID: 12, Chat: -100, Thread: 20, User: 900, Text: "Единый приказ наступать", Sent: time.Now(), Edited: time.Now()}}))
	var posts, rows int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=12`).Scan(&posts))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=12`).Scan(&rows))
	if posts != prevs || rows != parts+latest {
		t.Fatalf("repeat edit wrote again: posts=%d (was %d) rows=%d", posts, prevs, rows)
	}
}

// TestClosedWarAcceptsNothing proves: a closed conflict accepts no
// messages and writes nothing globally — no reply, no event, no link.
func TestClosedWarAcceptsNothing(t *testing.T) {
	g, fm, calls, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	testkit.Must(t, g.transaction(ctx, func(tx pgxLike) error {
		_, err := tx.Exec(ctx, `update battle set status='closed' where game_id=1 and thread_id=20`)
		return err
	}))
	n := len(fm.sent)
	before := *calls
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 10, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Пост в закрытом конфликте. 3 июня 1936 г.", Sent: time.Now()}}))
	if *calls != before {
		t.Fatalf("closed conflict probed the model")
	}
	for _, out := range fm.sent[n:] {
		if out.Chat == -100 {
			t.Fatalf("closed conflict replied: %q", out.Text)
		}
	}
	var count int
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=10`).Scan(&count))
	if count != 0 {
		t.Fatalf("closed conflict wrote an event: %d", count)
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=10`).Scan(&count))
	if count != 0 {
		t.Fatalf("closed conflict took an input: %d", count)
	}
}
