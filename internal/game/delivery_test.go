//go:build integration

package game

import (
	"context"
	"errors"
	"testing"
	"time"

	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
)

// TestDeliveryIntentRecordsOutcome proves that the game transaction and the
// network send are separate: a failed send is recorded as unknown and a repeated
// update does not send again.
func TestDeliveryIntentRecordsOutcome(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	fake := g.Messenger.(*fakeMessenger)
	fake.fail = errors.New("network down")

	upd := client.Update{ID: 7, Message: client.Message{ID: 70, Chat: 900, User: 900, Private: true, Text: "/start", Sent: time.Now()}}
	if err := g.Handle(ctx, upd); err != nil {
		t.Fatalf("transport failure must not replay the update: %v", err)
	}
	var status, code string
	var attempts int
	testkitQuery(t, g, `select status,coalesce(error_code,''),attempts from delivery_intent where update_id=7 order by ordinal limit 1`,
		&status, &code, &attempts)
	if status != "unknown" || code != "telegram.unknown" || attempts != 1 {
		t.Fatalf("status=%s code=%s attempts=%d", status, code, attempts)
	}

	// The duplicate update is acknowledged without a second send attempt.
	fake.fail = nil
	before := len(fake.sent)
	if err := g.Handle(ctx, upd); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != before {
		t.Fatal("a duplicate update resent an ambiguous message")
	}
	testkitQuery(t, g, `select status from delivery_intent where update_id=7 order by ordinal limit 1`, &status)
	if status != "unknown" {
		t.Fatalf("status changed to %s", status)
	}
}

// TestPendingIntentIsReplayedAfterCommit covers a crash between commit and the
// first send: the intent stays pending and is delivered once on the next pass.
func TestPendingIntentIsReplayedAfterCommit(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	fake := g.Messenger.(*fakeMessenger)
	if _, err := g.DB.Exec(ctx, `insert into delivery_intent(id,bot_id,update_id,ordinal,chat_id,body)
		values(gen_random_uuid(),42,99,1,900,'Готово')`); err != nil {
		t.Fatal(err)
	}
	if err := g.DeliverPending(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != 1 || fake.sent[0].Text != "Готово" {
		t.Fatalf("sent=%+v", fake.sent)
	}
	var status string
	testkitQuery(t, g, `select status from delivery_intent where update_id=99`, &status)
	if status != "sent" {
		t.Fatalf("status=%s", status)
	}
	// A second pass must not send it again.
	if err := g.DeliverPending(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.sent) != 1 {
		t.Fatal("sent intent was replayed")
	}
}

func testkitQuery(t *testing.T, g *Game, sql string, dest ...any) {
	t.Helper()
	if err := g.DB.QueryRow(context.Background(), sql).Scan(dest...); err != nil {
		t.Fatal(err)
	}
}
