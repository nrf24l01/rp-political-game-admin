//go:build integration

package game

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// TestPrivateFirstWordDoesNotEnterLogs reproduces A02: the first token of a
// private message may be a secret and must never be written verbatim.
func TestPrivateFirstWordDoesNotEnterLogs(t *testing.T) {
	g, _ := setup(t)
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	marker := "СЕКРЕТНЫЙ_ПЕРВЫЙ_ТОКЕН"
	if err := g.Handle(context.Background(), client.Update{ID: 1, Message: client.Message{
		ID: 1, Chat: 900, User: 777, Private: true, Text: marker + " и остальной вопрос", Sent: time.Now(),
	}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), marker) {
		t.Fatal("private first token leaked into logs")
	}
}

// TestFrozenRoundDoesNotConfirmSaved reproduces A05.
func TestFrozenRoundDoesNotConfirmSaved(t *testing.T) {
	g, _ := setup(t)
	ctx := context.Background()
	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version)
		values(1,20,1,1,'GB','DE','open',0)`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
		values(1,20,1,5,1,-100,'A','200 человек',now(),5,900)`)
	testkit.Must(t, err)
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.freezeRound(ctx, tx, 20, 900)
		return err
	}))

	// The calculation never freezes the round: the input saves normally
	// and the open round keeps accepting new posts.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{
		ID: 6, Chat: -100, Thread: 20, User: 101, Text: "Новая вводная", Sent: time.Now(),
	}}))
	var joined strings.Builder
	for _, out := range g.Messenger.(*fakeMessenger).sent {
		joined.WriteString(out.Text)
	}
	if strings.Contains(joined.String(), "round_frozen") {
		t.Fatalf("open round reported a frozen round: %q", joined.String())
	}
	var stored int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from battle_input where thread_id=20`).Scan(&stored))
	if stored != 2 {
		t.Fatalf("open round stored %d inputs", stored)
	}
	var status string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status from battle where game_id=1 and thread_id=20 and round_no=1`).Scan(&status))
	if status != "open" {
		t.Fatalf("calculation changed the status: %s", status)
	}
}
