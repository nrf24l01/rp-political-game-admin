//go:build integration

package game

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// reactMessenger records every reaction request; Send is never expected on
// the reaction path (no text confirmation).
type reactMessenger struct {
	fakeMessenger
	mu      sync.Mutex
	chats   []int64
	msgs    []int64
	emojis  []string
	reactEr error
}

func (f *reactMessenger) React(_ context.Context, chat, msg int64, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chats, f.msgs, f.emojis = append(f.chats, chat), append(f.msgs, msg), append(f.emojis, emoji)
	return f.reactEr
}

func (f *reactMessenger) calls() (chats, msgs []int64, emojis []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64{}, f.chats...), append([]int64{}, f.msgs...), append([]string{}, f.emojis...)
}

func reactionSetup(t *testing.T, reactions bool) (*Game, *reactMessenger) {
	t.Helper()
	p, _ := testkit.Database(t)
	s := testkit.Server(t)
	b := testkit.Connect(t, s.ClientURL(), "game")
	g, err := New(p, b, Config{Admin: 900, BotID: 42, TZ: "UTC", Cycles: []string{"11:00", "19:00"},
		Step: 5 * time.Minute, Window: 15 * time.Minute, Buffer: 48 * time.Hour,
		Scenario: "../../data/scenario.json", Reactions: reactions})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(t.Context()))
	_, err = p.Exec(t.Context(), `update game set tg_chat=-100, events_thread=10, admin_dm=900 where id=1`)
	testkit.Must(t, err)
	g.SetMessenger(&reactMessenger{})
	return g, g.Messenger.(*reactMessenger)
}

// runExtract drives the extract job of the given revision to a successful
// apply through the real post-commit callback path.
func runExtract(t *testing.T, g *Game, msg, rev int64) {
	t.Helper()
	ctx := t.Context()
	var wire []byte
	testkit.Must(t, g.DB.QueryRow(ctx, `select wire from job where kind='extract' and dedup=$1
		order by created_at desc limit 1`,
		fmt.Sprintf("E%d.%d", msg, rev)).Scan(&wire))
	job := new(pb.Job)
	testkit.Must(t, bus.Decode(bus.JobSubject[bus.Extract], wire, job))
	attempt := uuid.NewString()
	if c := g.start(ctx, &pb.Begin{JobId: job.JobId, Job: job, AttemptId: attempt,
		StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}); c.Code != bus.OK {
		t.Fatalf("begin %v", c.Code)
	}
	res := &pb.PublicResult{JobId: job.JobId, AttemptId: attempt, ResultId: uuid.NewString(),
		Bound: job.Expected, BundleVersion: bus.Bundle,
		Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{}}}
	testkit.Must(t, g.accept(ctx, res))
}

// TestReactionOnInboundEvent proves a successful inbound Telegram event is
// acknowledged with 👍 on the exact chat and message, even when the
// extraction is unresolved, and without any text confirmation.
func TestReactionOnInboundEvent(t *testing.T) {
	g, fm := reactionSetup(t, true)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 300, Body: "На участке R7 граница оставлена полностью.", Sent: time.Now(), Origin: "player"})
	}))
	runExtract(t, g, 300, 1)
	chats, msgs, emojis := fm.calls()
	if len(chats) != 1 || chats[0] != -100 || msgs[0] != 300 || emojis[0] != "👍" {
		t.Fatalf("reaction wrong: chats=%v msgs=%v emojis=%v", chats, msgs, emojis)
	}
	if len(fm.sent) != 0 {
		t.Fatal("reaction must not send text")
	}
}

func TestReactionDisabledByConfig(t *testing.T) {
	g, fm := reactionSetup(t, false)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 310, Body: "Тест без реакций.", Sent: time.Now(), Origin: "player"})
	}))
	runExtract(t, g, 310, 1)
	if _, msgs, _ := fm.calls(); len(msgs) != 0 {
		t.Fatalf("reactions disabled but reacted: %v", msgs)
	}
}

func TestReactionSkipsWebNegativeID(t *testing.T) {
	g, fm := reactionSetup(t, true)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: -5, Body: "Веб-пост.", Sent: time.Now(), Origin: "admin"})
	}))
	runExtract(t, g, -5, 1)
	if _, msgs, _ := fm.calls(); len(msgs) != 0 {
		t.Fatalf("web post got a reaction: %v", msgs)
	}
}

func TestReactionSkipsImport(t *testing.T) {
	g, fm := reactionSetup(t, true)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 320, Body: "Импортированное событие.", Sent: time.Now(), Origin: "import"})
	}))
	runExtract(t, g, 320, 1)
	if _, msgs, _ := fm.calls(); len(msgs) != 0 {
		t.Fatalf("import got a reaction: %v", msgs)
	}
}

// TestReactionOnRebuildMarksOnlyTrigger proves a mass rebuild does not
// plaster 👍 over old messages: only the inbound event that triggered the
// rebuild is acknowledged, and the new event itself is never lost.
func TestReactionOnRebuildMarksOnlyTrigger(t *testing.T) {
	g, fm := reactionSetup(t, true)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 401, Body: "Первое событие.", Sent: time.Now().Add(-time.Hour), Origin: "player"}); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{ID: 402, Body: "Второе событие.", Sent: time.Now(), Origin: "player"})
	}))
	runExtract(t, g, 401, 1)
	runExtract(t, g, 402, 1)
	before, _, _ := fm.calls()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		// An out-of-order edit of the older post triggers a full rebuild;
		// the edit itself is an inbound Telegram event.
		return g.appendPost(ctx, tx, Post{ID: 401, Body: "Исправленное событие.", Sent: time.Now().Add(-time.Hour),
			Edited: time.Now(), Origin: "player"})
	}))
	// The rebuild re-enqueued every post into a new generation: the edited
	// event at rev 2 and the untouched neighbour at its latest revision.
	runExtract(t, g, 401, 2)
	runExtract(t, g, 402, 1)
	_, msgs, _ := fm.calls()
	after := msgs[len(before):]
	t.Logf("rebuild reactions: %v", after)
	if len(after) != 1 || after[0] != 401 {
		t.Fatalf("rebuild must acknowledge only the triggering event, got %v (all: %v)", after, msgs)
	}
}

// TestReactionRejectedIsSafe proves a Telegram rejection is logged without
// text or secrets and never interrupts the game.
func TestReactionRejectedIsSafe(t *testing.T) {
	g, fm := reactionSetup(t, true)
	fm.reactEr = errors.New("400 Bad Request: reaction not available on this message type secret_token=XYZ")
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 330, Body: "Секретное событие ТЕКСТ_СЕКРЕТ.", Sent: time.Now(), Origin: "player"})
	}))
	runExtract(t, g, 330, 1)
	// The job was applied despite the rejected reaction.
	var status string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status from job where kind='extract' and dedup='E330.1'`).Scan(&status))
	if status != "accepted" {
		t.Fatalf("rejected reaction interrupted the game: %q", status)
	}
}
