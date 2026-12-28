package game

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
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
	// dateProbe resolves the signature date of one events post over the
	// event-date subject. Real NATS in New; tests inject a stub.
	dateProbe func(ctx context.Context, text string) (string, error)
	// admins is the resolved trusted-host list: the primary owner first,
	// then telegram.admin_user_ids. It is captured at startup; a host removed
	// from config loses all rights on the next restart.
	admins []int64
	// WebHub fans out import and sandbox progress to the admin panel; nil
	// when the web UI is disabled.
	WebHub *web.Hub
}

// IsAdmin reports whether the Telegram user is a trusted host. Group
// administrators without a config entry are not hosts.
func (g *Game) IsAdmin(user int64) bool { return slices.Contains(g.admins, user) }

// AdminIDs returns the trusted-host list.
func (g *Game) AdminIDs() []int64 { return g.admins }

// New wires the game service. A failure to seed the HMAC key stops startup
// instead of silently producing a predictable grant.
func New(p *pgxpool.Pool, b *bus.Bus, c Config) (*Game, error) {
	g := &Game{DB: p, repo: postgres.NewRepo(p), Bus: b, Config: c, Now: time.Now, admins: c.AdminIDs()}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, fmt.Errorf("hmac_seed: %w", err)
	}
	g.hmacKey = key
	// The real probe asks the engine over the event-date subject. It runs
	// only outside the game-locked transaction (Handle probes before it).
	if b != nil {
		g.dateProbe = func(ctx context.Context, text string) (string, error) {
			var reply bus.EventDateReply
			if err := b.RequestJSON(ctx, bus.EventDateSubject, bus.EventDateRequest{Text: text}, &reply, time.Minute); err != nil {
				return "", err
			}
			if !reply.OK {
				// A provider or model failure is a retryable error, never an
				// absence of a date; the fixed reply code travels alone.
				return "", errors.New(reply.Error)
			}
			return reply.Day, nil
		}
	}
	js, err := jobs.New(jobs.Deps{
		Repo: g.repo, Bus: b, Now: func() time.Time { return g.Now() }, Key: key,
		Prepare: g.prepare, Apply: g.apply, Read: g.tool, Reserve: g.reserve,
		Current: g.check, Notify: g.notify,
	})
	if err != nil {
		return nil, err
	}
	g.Jobs = js
	g.countries = &countries.Service{Repo: g.repo, Admins: c.AdminIDs()}
	g.battles = &battles.Service{Repo: g.repo, Scenario: g.Scenario, Jobs: g.Jobs}
	g.knowledge = &knowledge.Service{Repo: g.repo, Scenario: g.Scenario, Key: key, Battles: g.battles,
		DynamicEntities: g.dynamicEntities}
	g.delivery = &delivery.Service{Repo: g.repo, BotID: c.BotID}
	g.secrets = &secrets.Service{Repo: g.repo, Admins: c.AdminIDs()}
	g.admin = &administration.Service{Repo: g.repo, Admins: c.AdminIDs()}
	g.chronicle = &chronicle.Service{Repo: g.repo, Jobs: g.Jobs, Knowledge: g.knowledge,
		ScenarioPath: c.Scenario, Admin: c.Admin, TZ: c.TZ, Mark: g.mark}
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
