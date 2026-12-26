package game

import (
	"context"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/chronicle"
)

type (
	Post       = chronicle.Post
	projection = chronicle.Projection
)

func (g *Game) Init(ctx context.Context) error {
	if err := g.chronicle.Init(ctx); err != nil {
		return err
	}
	g.Scenario = g.chronicle.Scenario
	g.battles.Scenario = g.Scenario
	g.knowledge.Scenario = g.Scenario
	return nil
}

func (g *Game) appendPost(ctx context.Context, tx pgx.Tx, p Post) error {
	return g.chronicle.AppendPost(ctx, tx, p)
}

func (g *Game) rebuild(ctx context.Context, tx pgx.Tx, head int64) error {
	return g.chronicle.Rebuild(ctx, tx, head)
}

func (g *Game) apply(ctx context.Context, tx pgx.Tx, r *Run, v *pb.PublicResult) (func(), error) {
	return g.chronicle.Apply(ctx, tx, r, v)
}

func (g *Game) source(ctx context.Context, tx pgx.Tx, m Meta) (domain.Source, error) {
	return g.chronicle.Source(ctx, tx, m)
}
