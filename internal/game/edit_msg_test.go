//go:build integration

package game

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// Regression: a callback update must use the bot message id (u.Message.ID)
// as the edit target, never the update_id. update_id stays the dedupe key.
func TestCallbackEditMsgUsesMessageID(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	const (
		updateID = 777_001
		msgID    = 42
		adminID  = 900
		chatID   = 900
	)

	run := func(t *testing.T, version int64, update, msg int64) int64 {
		t.Helper()
		token := uuid.NewString()
		testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
			return g.repo.AddAction(ctx, tx, token, adminID, chatID, version, "menu")
		}))
		u := telegram.Update{
			ID:         update,
			Callback:   token,
			CallbackID: "cbq-" + token,
			Message:    telegram.Message{ID: msg, Chat: chatID, User: adminID},
		}
		testkit.Must(t, g.Handle(ctx, u))
		var edit int64
		testkit.Must(t, g.DB.QueryRow(ctx,
			`select edit_msg from delivery_intent where bot_id=$1 and update_id=$2`,
			g.Config.BotID, update).Scan(&edit))
		return edit
	}

	// Current version: normal callback through runAction.
	if got := run(t, g.currentVersion(t), updateID, msgID); got != msgID {
		t.Fatalf("normal callback edit_msg=%d, want message id %d (update_id %d)", got, msgID, updateID)
	}

	// Stale version: legacy callback path renders the main menu.
	if got := run(t, 1<<30, updateID+1, msgID+1); got != msgID+1 {
		t.Fatalf("stale callback edit_msg=%d, want message id %d (update_id %d)", got, msgID+1, updateID+1)
	}
}

func (g *Game) currentVersion(t *testing.T) int64 {
	var v int64
	testkit.Must(t, g.transaction(t.Context(), func(tx pgx.Tx) error {
		v = g.configVersion(t.Context(), tx)
		return nil
	}))
	return v
}
