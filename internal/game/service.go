package game

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/administration"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/chronicle"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/countries"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/delivery"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/knowledge"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/schedule"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/secrets"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// Game is the composition root of the inbound Telegram adapter and the game
// operations. Storage, job state machine and delivery are separate packages.
type Game struct {
	DB        *pgxpool.Pool
	repo      *postgres.Repo
	Bus       *bus.Bus
	Config    Config
	Now       func() time.Time
	Scenario  domain.Scenario
	Messenger Messenger
	Reactions bool
	Jobs      *jobs.Service
	countries *countries.Service
	battles   *battles.Service
	knowledge *knowledge.Service
	delivery  *delivery.Service
	schedule  *schedule.Service
	chronicle *chronicle.Service
	secrets   *secrets.Service
	admin     *administration.Service
	hmacKey   [32]byte
	// WebHub fans out import and sandbox progress to the admin panel; nil
	// when the web UI is disabled.
	WebHub *web.Hub
}

// New wires the game service. A failure to seed the HMAC key stops startup
// instead of silently producing a predictable grant.
func New(p *pgxpool.Pool, b *bus.Bus, c Config) (*Game, error) {
	g := &Game{DB: p, repo: postgres.NewRepo(p), Bus: b, Config: c, Now: time.Now}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, fmt.Errorf("hmac_seed: %w", err)
	}
	g.hmacKey = key
	js, err := jobs.New(jobs.Deps{
		Repo: g.repo, Bus: b, Now: func() time.Time { return g.Now() }, Key: key,
		Prepare: g.prepare, Apply: g.apply, Read: g.tool, Reserve: g.reserve,
		Current: g.check, Notify: g.notify,
	})
	if err != nil {
		return nil, err
	}
	g.Jobs = js
	g.countries = &countries.Service{Repo: g.repo, Admin: c.Admin}
	g.battles = &battles.Service{Repo: g.repo, Scenario: g.Scenario, Jobs: g.Jobs}
	g.knowledge = &knowledge.Service{Repo: g.repo, Scenario: g.Scenario, Key: key, Battles: g.battles}
	g.delivery = &delivery.Service{Repo: g.repo, BotID: c.BotID}
	g.secrets = &secrets.Service{Repo: g.repo, Admin: c.Admin}
	g.admin = &administration.Service{Repo: g.repo, Admin: c.Admin}
	g.chronicle = &chronicle.Service{Repo: g.repo, Jobs: g.Jobs, Knowledge: g.knowledge,
		ScenarioPath: c.Scenario, Admin: c.Admin, TZ: c.TZ, NPCCountries: c.NPCCountries, Mark: g.mark}
	g.schedule = &schedule.Service{Repo: g.repo, Jobs: g.Jobs, TZ: c.TZ, Cycles: c.Cycles, Step: c.Step, Window: c.Window, Now: func() time.Time { return g.Now() },
		AppendPost: func(ctx context.Context, tx pgx.Tx, id int64, body string, sent time.Time) error {
			return g.appendPost(ctx, tx, Post{ID: id, Body: body, Origin: "npc", Sent: sent})
		},
	}
	return g, nil
}

// transaction runs fn under the single game row lock.
func (g *Game) transaction(ctx context.Context, fn func(pgx.Tx) error) error {
	return g.repo.InTx(ctx, fn)
}

// Ready reports whether migrations and the initial game row are available.
func (g *Game) Ready(ctx context.Context) error { return g.repo.GameRowExists(ctx, g.DB) }
