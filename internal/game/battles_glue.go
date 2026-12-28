package game

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

type battleRow = postgres.BattleRow

func (g *Game) battle(ctx context.Context, tx pgx.Tx, thread int64) (*battleRow, error) {
	return g.battles.Battle(ctx, tx, thread)
}

func (g *Game) registerThread(ctx context.Context, tx pgx.Tx, thread int64, a, b string) (*battleRow, error) {
	return g.battles.RegisterThread(ctx, tx, thread, a, b)
}

// appendBattleInput stores one marked input (/a, /b or the admin's own
// вводная path). The group routing goes through appendPart: it parses the
// [A]/[B] markers the same way the buffered replay does.
func (g *Game) appendBattleInput(ctx context.Context, tx pgx.Tx, thread, msg, user int64, side, body string, sent time.Time, edited *time.Time, update int64, trusted bool, historicalTag string) error {
	return g.battles.AppendInput(ctx, tx, thread, msg, user, side, body, sent, edited, update, trusted, historicalTag)
}

// freezeRound freezes one round on behalf of the acting host: web requests
// carry it in the context, Telegram actions pass the update author.
func (g *Game) freezeRound(ctx context.Context, tx pgx.Tx, thread, initiator int64) (*pb.Job, error) {
	return g.battles.Freeze(ctx, tx, thread, g.initiatorOf(ctx, initiator))
}

func (g *Game) rerunRound(ctx context.Context, tx pgx.Tx, thread, initiator int64) (*pb.Job, error) {
	return g.battles.RerunWith(ctx, tx, thread, g.initiatorOf(ctx, initiator))
}

// initiatorOf resolves the acting Telegram host: the web layer stores it in
// the context; Telegram call sites pass the update author explicitly.
func (g *Game) initiatorOf(ctx context.Context, telegramActor int64) int64 {
	if id := web.HostFrom(ctx); id != 0 {
		return id
	}
	if telegramActor != 0 {
		return telegramActor
	}
	return g.Config.Admin
}

func (g *Game) battleInput(ctx context.Context, tx pgx.Tx, r *Run) (*domain.Round, error) {
	return g.battles.Input(ctx, tx, r)
}

func (g *Game) closeRound(ctx context.Context, thread int64) error {
	return g.battles.Close(ctx, thread)
}

func (g *Game) nextRound(ctx context.Context, tx pgx.Tx, thread int64) (*battleRow, error) {
	return g.battles.NextRound(ctx, tx, thread)
}

func (g *Game) parsePools(side, text string) []domain.Pool {
	if g.battles == nil {
		tmp := &battles.Service{Scenario: g.Scenario}
		return tmp.ParsePools(side, text)
	}
	return g.battles.ParsePools(side, text)
}

func (g *Game) autoPartiesGlue(ctx context.Context, tx pgx.Tx, thread int64, title string) (string, string, bool, error) {
	return g.battles.AutoParties(ctx, tx, thread, title)
}

// ErrSideConflict is the refusal of an A/B marking that would make a
// player command the opposite side.
var ErrSideConflict = battles.ErrSideConflict

// intentButtons maps a transport keyboard to the stored intent keyboard.
func intentButtons(rows [][]telegram.Button) [][]postgres.TelegramButton {
	if len(rows) == 0 {
		return nil
	}
	out := make([][]postgres.TelegramButton, 0, len(rows))
	for _, row := range rows {
		r := make([]postgres.TelegramButton, 0, len(row))
		for _, b := range row {
			r = append(r, postgres.TelegramButton{Text: b.Text, Data: b.Data})
		}
		out = append(out, r)
	}
	return out
}
