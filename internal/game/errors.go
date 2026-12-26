package game

import (
	"errors"
	"fmt"

	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/countries"
)

// Stable operation errors. Telegram views translate these to distinct texts;
// a database failure is never mapped to one of them.
var (
	ErrRoundFrozen    = battles.ErrRoundFrozen
	ErrNoBattle       = errors.New("battle_not_found")
	ErrCountryMissing = countries.ErrCountryMissing
	ErrInvalidPlayer  = countries.ErrInvalidPlayer
	ErrStaleAction    = errors.New("stale_action")
	ErrForbidden      = countries.ErrForbidden
)

// Code returns a stable, non-secret error code for logs and metrics.
func Code(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrRoundFrozen):
		return "battle.round_frozen"
	case errors.Is(err, ErrNoBattle):
		return "battle.not_found"
	case errors.Is(err, ErrCountryMissing):
		return "country.not_found"
	case errors.Is(err, ErrInvalidPlayer):
		return "player.invalid"
	case errors.Is(err, ErrStaleAction):
		return "action.stale"
	case errors.Is(err, ErrForbidden):
		return "access.forbidden"
	case errors.Is(err, ErrInvalid):
		return "input.invalid"
	case errors.Is(err, ErrPending):
		return "projection.pending"
	case errors.Is(err, ErrStale):
		return "snapshot.stale"
	}
	return "internal"
}

func wrapf(base error, format string, args ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), base)
}
