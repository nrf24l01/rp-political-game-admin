package game

import "context"

func (g *Game) TickNPC(ctx context.Context) { g.schedule.Tick(ctx) }

func (g *Game) startSlots(ctx context.Context)      { g.schedule.StartSlots(ctx) }
func (g *Game) publishPrepared(ctx context.Context) { g.schedule.PublishPrepared(ctx) }
