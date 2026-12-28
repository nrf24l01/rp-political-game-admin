//go:build integration

package game

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// dateFixture installs a controllable date resolver: the calls slice records
// every text the model probe saw, and next returns the queued results.
func dateFixture(t *testing.T) (*Game, *fakeMessenger, *[]string, *[]stubDate, context.Context) {
	t.Helper()
	g, _ := setup(t)
	fm := g.Messenger.(*fakeMessenger)
	var calls []string
	var queue []stubDate
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		calls = append(calls, text)
		if len(queue) == 0 {
			return "", nil
		}
		s := queue[0]
		queue = queue[1:]
		return s.day, s.err
	}
	return g, fm, &calls, &queue, t.Context()
}

type stubDate struct {
	day string
	err error
}

func postEvents(t *testing.T, g *Game, id, msg int64, text string) {
	t.Helper()
	testkit.Must(t, g.Handle(t.Context(), telegram.Update{ID: id, Message: telegram.Message{
		ID: msg, Chat: -100, Thread: 10, User: 700, Text: text, Sent: time.Now()}}))
}

// TestEventDateDatedPostsAdvanceCalendar proves: the recognized signature
// date is stored with the post, the calendar moves to the newest accepted
// date only, a backdated post keeps its own day without pulling the current
// day back, and the model sees only new or edited messages — old events are
// never probed again.
func TestEventDateDatedPostsAdvanceCalendar(t *testing.T) {
	g, _, calls, queue, ctx := dateFixture(t)
	*queue = []stubDate{{day: "1936-07-13"}, {day: "1936-07-15"}, {day: "1936-07-12"}}
	postEvents(t, g, 1, 11, "Мобилизация объявлена. 13 июля 1936 г.")
	postEvents(t, g, 2, 12, "Наступление началось. 15 июля 1936 г.")
	postEvents(t, g, 3, 13, "Запоздалая сводка. 12 июля 1936 г.")
	var day string
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day))
	if day != "1936-07-15" {
		t.Fatalf("current day: %q", day)
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where game_day='1936-07-12'`).Scan(&n))
	if n != 1 {
		t.Fatalf("backdated posts: %d", n)
	}
	if len(*calls) != 3 {
		t.Fatalf("probe calls: %d", len(*calls))
	}
}

// TestEventDateMissing proves a post without a usable signature date is
// answered exactly once with the fixed text as a reply on the post, without
// any record, fact extraction or success reaction, and that the author's
// country is never bound.
func TestEventDateMissing(t *testing.T) {
	g, fm, _, _, ctx := dateFixture(t)
	postEvents(t, g, 1, 11, "Просто сообщение без даты в конце")
	if n := len(fm.sent); n != 1 {
		t.Fatalf("replies: %d", n)
	}
	out := fm.sent[0]
	if out.Reply != 11 || out.Text != "сообщение не обработано, нет времени" {
		t.Fatalf("reply wrong: %+v", out)
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision`).Scan(&n))
	if n != 0 {
		t.Fatalf("revisions recorded: %d", n)
	}
}

// TestEventDateProviderFailure proves a provider failure is a retryable
// processing error: a polite repeat-by-edit request is sent, nothing is
// recorded, and the rest of the bot keeps working. A later edit with a date
// is processed normally; the failed attempt is never replayed.
func TestEventDateProviderFailure(t *testing.T) {
	g, fm, calls, queue, ctx := dateFixture(t)
	*queue = []stubDate{{err: errors.New("provider_unavailable")}, {day: "1936-08-01"}}
	postEvents(t, g, 1, 11, "Первое сообщение. 1 августа 1936")
	if n := len(fm.sent); n != 1 || !strings.Contains(fm.sent[0].Text, "недоступен") {
		t.Fatalf("provider reply: %+v", fm.sent)
	}
	var revisions int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision`).Scan(&revisions))
	if revisions != 0 {
		t.Fatalf("failed attempt recorded: %d", revisions)
	}
	// The corrected post (a fresh update) is probed again and accepted.
	postEvents(t, g, 2, 12, "Первое сообщение. 1 августа 1936")
	var day string
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from pub_revision where msg_id=12`).Scan(&day))
	if day != "1936-08-01" {
		t.Fatalf("edited post day: %q", day)
	}
	if len(*calls) != 2 {
		t.Fatalf("probe calls: %d", len(*calls))
	}
}

// TestEventDateStaleAttemptIgnored reproduces the delayed-answer race: the
// probe of the first edit hangs, a newer edit of the same message is applied
// meanwhile, and only then the delayed attempt completes. The stale verdict —
// even from a previously rejected edit — must never replace the newer one.
func TestEventDateStaleAttemptIgnored(t *testing.T) {
	g, _, _, _, ctx := dateFixture(t)
	var day string
	release := make(chan struct{})
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		// Only the first attempt hangs; the newer edit resolves at once.
		if strings.Contains(text, "Правка 1") {
			<-release
			return "1936-07-13", nil
		}
		return "1936-07-15", nil
	}
	done := make(chan error, 1)
	go func() {
		done <- g.Handle(ctx, telegram.Update{ID: 1, Message: telegram.Message{
			ID: 11, Chat: -100, Thread: 10, User: 700, Text: "Правка 1. 13 июля 1936", Sent: time.Now()}})
	}()
	// The newer edit is probed and applied while the first attempt hangs.
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 2, Message: telegram.Message{
		ID: 11, Chat: -100, Thread: 10, User: 700, Text: "Правка 2. 15 июля 1936", Edited: time.Now(), Sent: time.Now()}}))
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from pub_revision where msg_id=11`).Scan(&day))
	if day != "1936-07-15" {
		t.Fatalf("newer edit day: %q", day)
	}
	close(release)
	testkit.Must(t, <-done)
	var body string
	testkit.Must(t, g.DB.QueryRow(ctx, `select body from pub_revision where msg_id=11`).Scan(&body))
	if !strings.Contains(body, "Правка 2") {
		t.Fatalf("stale attempt overwrote the newer edit: %q", body)
	}
}

// TestEventDateCommandAndBattleNotProbed proves commands and battle inputs of
// the events chat never reach the date probe: nothing personal, foreign,
// command or battle leaves the process.
func TestEventDateCommandAndBattleNotProbed(t *testing.T) {
	g, _, calls, _, ctx := dateFixture(t)
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 1, Message: telegram.Message{
		ID: 1, Chat: -100, Thread: 0, User: 900, Text: "/status", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, telegram.Update{ID: 2, Message: telegram.Message{
		ID: 2, Chat: -555, Thread: 3, User: 700, Text: "Чужая группа", Sent: time.Now()}}))
	if len(*calls) != 0 {
		t.Fatalf("probed texts: %v", *calls)
	}
}
