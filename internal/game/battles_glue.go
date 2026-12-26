package game

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

type battleRow = postgres.BattleRow

func (g *Game) battle(ctx context.Context, tx pgx.Tx, thread int64) (*battleRow, error) {
	return g.battles.Battle(ctx, tx, thread)
}

func (g *Game) registerThread(ctx context.Context, tx pgx.Tx, thread int64, a, b string) (*battleRow, error) {
	return g.battles.RegisterThread(ctx, tx, thread, a, b)
}

func (g *Game) appendBattleInput(ctx context.Context, tx pgx.Tx, thread, msg, user int64, side, body string, sent time.Time, edited *time.Time, update int64) error {
	return g.battles.AppendInput(ctx, tx, thread, msg, user, side, body, sent, edited, update)
}

func (g *Game) freezeRound(ctx context.Context, tx pgx.Tx, thread int64) (*pb.Job, error) {
	return g.battles.Freeze(ctx, tx, thread)
}

func (g *Game) rerunRound(ctx context.Context, tx pgx.Tx, thread int64) (*pb.Job, error) {
	return g.battles.Rerun(ctx, tx, thread)
}

func (g *Game) battleInput(ctx context.Context, tx pgx.Tx, r *Run) (*domain.Round, error) {
	return g.battles.Input(ctx, tx, r)
}

func (g *Game) closeRound(ctx context.Context, thread int64) error {
	return g.battles.Close(ctx, thread)
}

func (g *Game) nextRound(ctx context.Context, thread int64) (*battleRow, error) {
	return g.battles.NextRound(ctx, thread)
}

func (g *Game) parsePools(side, text string) []domain.Pool {
	if g.battles == nil {
		tmp := &battles.Service{Scenario: g.Scenario}
		return tmp.ParsePools(side, text)
	}
	return g.battles.ParsePools(side, text)
}
