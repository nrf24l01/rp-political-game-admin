package game

import (
	"context"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
)

func (g *Game) tool(ctx context.Context, tx pgx.Tx, r *Run, q *pb.Read) ([]byte, error) {
	return g.knowledge.Tool(ctx, tx, r, q)
}

func (g *Game) public(ctx context.Context, tx pgx.Tx, r *Run, query string) (domain.Context, error) {
	return g.knowledge.Public(ctx, tx, r, query)
}

func (g *Game) register(ctx context.Context, tx pgx.Tx, r *Run, ids []string) error {
	return g.knowledge.Register(ctx, tx, r, ids)
}

func (g *Game) allowed(ctx context.Context, tx pgx.Tx, r *Run) (domain.Allowed, error) {
	return g.knowledge.Allowed(ctx, tx, r)
}
