// Package engine is the stable face of the engine process. The implementation
// lives in worker (JetStream pull and ACK/NAK), workflows (stage sequences),
// runtime (budget, schema, tools) and provider (HTTP). cmd/engine and the
// acceptance tests keep using this package, so none of them needs to know how
// the internals are split.
package engine

import (
	"context"

	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/workflows"
)

// Workflow returns a public EXTRACT/NPC result or a private BATTLE/ANSWER payload.
type Workflow = worker.Workflow

// Service runs workflows against one model transport and broker connection.
type Service = workflows.Service

// Config carries the immutable stage limits of one engine process.
type Config = runtime.Config

// Workflow failures with a specific disposition. Other errors are transient.
var (
	ErrInvalid = worker.ErrInvalid
	ErrStale   = worker.ErrStale
	ErrSkip    = worker.ErrSkip
)

// Run consumes jobs until cancellation, then drains the handlers.
func Run(ctx context.Context, b *bus.Bus, work Workflow) error {
	return worker.Run(ctx, b, work)
}

// RunSandbox registers the direct request/reply subjects used by the web
// admin UI (isolated test battles, tag suggestions), then consumes jobs.
// Sandbox traffic never enters JetStream and is answered only in replies.
func RunSandbox(ctx context.Context, b *bus.Bus, svc *Service) error {
	if _, err := svc.SubscribeBattle(); err != nil {
		return err
	}
	if _, err := svc.SubscribeTags(); err != nil {
		return err
	}
	if _, err := svc.SubscribeEventDate(); err != nil {
		return err
	}
	return worker.Run(ctx, b, svc.Workflow)
}
