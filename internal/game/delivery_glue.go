package game

import (
	"context"
	"errors"

	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
)

// Messenger is the outbound Telegram adapter used by the composition root.
type Messenger interface {
	Send(context.Context, telegram.Out) (telegram.Message, error)
	React(context.Context, int64, int64, string) error
	Ack(context.Context, string) error
	// GetChatMember returns the current membership of one user. Optional:
	// the web tag hints degrade gracefully when the transport lacks it.
	GetChatMember(context.Context, int64, int64) (telegram.ChatMember, error)
}

type senderAdapter struct{ m Messenger }

// Send maps the stored intent keyboard to the transport buttons here, at
// the game boundary: the delivery port stays on stored primitives.
func (a senderAdapter) Send(ctx context.Context, chat, thread, reply, edit int64, text string, buttons [][]postgres.TelegramButton) (int64, bool, error) {
	msg, err := a.m.Send(ctx, telegram.Out{Chat: chat, Thread: thread, Reply: reply, Edit: edit, Text: text, Buttons: transportButtons(buttons)})
	if errors.Is(err, telegram.ErrRejected) {
		return 0, true, err
	}
	return msg.ID, false, err
}

func (a senderAdapter) Ack(ctx context.Context, id string) error { return a.m.Ack(ctx, id) }

// transportButtons maps the stored intent keyboard to transport buttons.
func transportButtons(stored [][]postgres.TelegramButton) [][]telegram.Button {
	if len(stored) == 0 {
		return nil
	}
	out := make([][]telegram.Button, 0, len(stored))
	for _, row := range stored {
		r := make([]telegram.Button, 0, len(row))
		for _, b := range row {
			r = append(r, telegram.Button{Text: b.Text, Data: b.Data})
		}
		out = append(out, r)
	}
	return out
}

func (g *Game) deliverUpdate(ctx context.Context, updateID int64) error {
	return g.delivery.DeliverUpdate(ctx, updateID)
}
func (g *Game) DeliverPending(ctx context.Context) error { return g.delivery.DeliverPending(ctx) }
func (g *Game) sweepIntents(ctx context.Context)         { g.delivery.Sweep(ctx) }

// SetMessenger wires the outbound port for all delivery paths.
func (g *Game) SetMessenger(m Messenger) {
	g.Messenger = m
	adapter := senderAdapter{m: m}
	if g.delivery != nil {
		g.delivery.Sender = adapter
	}
	if g.schedule != nil {
		g.schedule.Sender = adapter
	}
}
