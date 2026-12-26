package game

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/countries"
)

// Assignment is the outcome of one country operation.
type Assignment = countries.Assignment

func (g *Game) assignPlayer(ctx context.Context, tx pgx.Tx, actorID int64, code string, playerID int64) (Assignment, error) {
	return g.countries.Assign(ctx, tx, actorID, code, playerID)
}

func (g *Game) setCountryActive(ctx context.Context, tx pgx.Tx, actorID int64, code string, active bool) error {
	return g.countries.SetActive(ctx, tx, actorID, code, active)
}

func (g *Game) setNPCEnabled(ctx context.Context, tx pgx.Tx, actorID int64, code string, enabled bool) (int64, error) {
	return g.countries.SetNPCEnabled(ctx, tx, actorID, code, enabled)
}

func normalizeCountry(code string) string { return countries.Normalize(code) }

func assignErrorKey(err error) string {
	switch {
	case errors.Is(err, countries.ErrForbidden):
		return "forbidden"
	case errors.Is(err, countries.ErrInvalidPlayer):
		return "assign_invalid_player"
	case errors.Is(err, countries.ErrCountryMissing):
		return "country_not_found"
	default:
		return "invalid"
	}
}

func countryErrorKey(err error) string {
	if errors.Is(err, countries.ErrCountryMissing) {
		return "country_not_found"
	}
	if errors.Is(err, countries.ErrForbidden) {
		return "forbidden"
	}
	return "invalid"
}

func (g *Game) setScheduleEnabled(ctx context.Context, tx pgx.Tx, actor int64, enabled bool) error {
	if actor != g.Config.Admin {
		return ErrForbidden
	}
	return g.repo.SetScheduleEnabled(ctx, tx, enabled)
}
