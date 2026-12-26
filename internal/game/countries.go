package game

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
)

// Assignment is the outcome of one country operation. Both a slash command and
// an inline button call assignPlayer, so rights and final state cannot drift.
type Assignment struct {
	Code           string
	PlayerID       int64
	CancelledSlots int64
	Changed        bool
}

// assignPlayer transfers a country to a player inside the caller's transaction.
// Authorization is repeated here, not inferred from a rendered button.
func (g *Game) assignPlayer(ctx context.Context, tx pgx.Tx, actorID int64, code string, playerID int64) (Assignment, error) {
	out := Assignment{Code: normalizeCountry(code), PlayerID: playerID}
	if actorID != g.Config.Admin {
		return out, ErrForbidden
	}
	if playerID <= 0 {
		return out, ErrInvalidPlayer
	}
	if out.Code == "" {
		return out, ErrCountryMissing
	}
	current, err := g.repo.CountryForUpdate(ctx, tx, out.Code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrCountryMissing
		}
		return out, err
	}
	if current != nil && *current == playerID {
		return out, nil
	}
	rows, err := g.repo.SetCountryPlayer(ctx, tx, out.Code, playerID)
	if err != nil {
		return out, err
	}
	if rows == 0 {
		return out, ErrCountryMissing
	}
	cancelled, err := g.repo.CancelPreparedSlots(ctx, tx, out.Code)
	if err != nil {
		return out, err
	}
	if err := g.repo.BumpConfig(ctx, tx); err != nil {
		return out, err
	}
	out.Changed = true
	out.CancelledSlots = cancelled
	audit.Command(0, 0, 0, actorID, 0, "/assign", "applied", map[string]any{"country": out.Code, "player": playerID})
	return out, nil
}

// setCountryActive pauses or resumes NPC calculation for one country without
// changing its owner or its NPC switch.
func (g *Game) setCountryActive(ctx context.Context, tx pgx.Tx, actorID int64, code string, active bool) error {
	if actorID != g.Config.Admin {
		return ErrForbidden
	}
	code = normalizeCountry(code)
	rows, err := g.repo.SetCountryActive(ctx, tx, code, active)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrCountryMissing
	}
	return g.repo.BumpConfig(ctx, tx)
}

// setNPCEnabled flips the administrator switch for a free NPC country. Disabling
// cancels future and prepared slots; enabling never reopens sent or unknown ones.
func (g *Game) setNPCEnabled(ctx context.Context, tx pgx.Tx, actorID int64, code string, enabled bool) (int64, error) {
	if actorID != g.Config.Admin {
		return 0, ErrForbidden
	}
	code = normalizeCountry(code)
	rows, err := g.repo.SetNPCEnabled(ctx, tx, code, enabled)
	if err != nil {
		return 0, err
	}
	if rows == 0 {
		return 0, ErrCountryMissing
	}
	var cancelled int64
	if !enabled {
		cancelled, err = g.repo.CancelPreparedSlots(ctx, tx, code)
		if err != nil {
			return 0, err
		}
	} else if err := g.repo.ReopenCancelledSlots(ctx, tx, code); err != nil {
		return 0, err
	}
	if err := g.repo.BumpConfig(ctx, tx); err != nil {
		return 0, err
	}
	audit.Command(0, 0, 0, actorID, 0, "country:npc", "applied", map[string]any{"country": code, "npc_enabled": enabled})
	return cancelled, nil
}

func normalizeCountry(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}

// assignErrorKey maps an operation error to a view key without inventing text
// in the transport layer.
func assignErrorKey(err error) string {
	switch {
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, ErrInvalidPlayer):
		return "assign_invalid_player"
	case errors.Is(err, ErrCountryMissing):
		return "country_not_found"
	default:
		return "invalid"
	}
}

func countryErrorKey(err error) string {
	if errors.Is(err, ErrCountryMissing) {
		return "country_not_found"
	}
	if errors.Is(err, ErrForbidden) {
		return "forbidden"
	}
	return "invalid"
}
