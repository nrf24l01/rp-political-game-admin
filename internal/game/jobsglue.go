package game

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
)

// Type aliases keep the game service readable while the state machine lives in
// its own package.
type (
	Run  = jobs.Run
	Meta = jobs.Meta
)

var (
	ErrStale   = jobs.ErrStale
	ErrPending = jobs.ErrPending
	ErrInvalid = jobs.ErrInvalid
)

func (g *Game) enqueue(ctx context.Context, tx pgx.Tx, k pb.Kind, dedup string, generation int64, v *pb.Versions, meta Meta, expires time.Time) (*pb.Job, error) {
	return g.Jobs.Enqueue(ctx, tx, k, dedup, generation, v, meta, expires)
}

func (g *Game) enqueueWithInput(ctx context.Context, tx pgx.Tx, k pb.Kind, dedup, inputID string, generation int64, v *pb.Versions, meta Meta, expires time.Time) (*pb.Job, error) {
	return g.Jobs.EnqueueWithInput(ctx, tx, k, dedup, inputID, generation, v, meta, expires)
}

func (g *Game) PublishOutbox(ctx context.Context) error { return g.Jobs.PublishOutbox(ctx) }
func (g *Game) Serve(ctx context.Context) error         { return g.Jobs.Serve(ctx) }

func (g *Game) start(ctx context.Context, in *pb.Begin) *pb.ContextReply {
	return g.Jobs.Begin(ctx, in)
}
func (g *Game) accept(ctx context.Context, v *pb.PublicResult) error {
	return g.Jobs.Accept(ctx, v)
}
func (g *Game) receipt(ctx context.Context, id, attempt, reason string, d *pb.Deliver) *pb.Receipt {
	return g.Jobs.Receipt(ctx, id, attempt, reason, d)
}
func (g *Game) grant(r *Run) []byte { return g.Jobs.Grant(r) }
