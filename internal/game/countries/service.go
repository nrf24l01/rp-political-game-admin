package countries

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

// Service owns country assignment and NPC switches.
type Service struct {
	Repo *postgres.Repo
	// Admins lists trusted hosts; the primary owner is first.
	Admins []int64
}

var (
	ErrForbidden      = errors.New("forbidden")
	ErrInvalidPlayer  = errors.New("invalid_player")
	ErrCountryMissing = errors.New("country_not_found")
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
func (s *Service) Assign(ctx context.Context, tx pgx.Tx, actorID int64, code string, playerID int64) (Assignment, error) {
	out := Assignment{Code: Normalize(code), PlayerID: playerID}
	if !slices.Contains(s.Admins, actorID) {
		return out, ErrForbidden
	}
	if playerID <= 0 {
		return out, ErrInvalidPlayer
	}
	if out.Code == "" {
		return out, ErrCountryMissing
	}
	current, err := s.Repo.CountryForUpdate(ctx, tx, out.Code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrCountryMissing
		}
		return out, err
	}
	if current != nil && *current == playerID {
		return out, nil
	}
	rows, err := s.Repo.SetCountryPlayer(ctx, tx, out.Code, playerID)
	if err != nil {
		return out, err
	}
	if rows == 0 {
		return out, ErrCountryMissing
	}
	cancelled, err := s.Repo.CancelPreparedSlots(ctx, tx, out.Code)
	if err != nil {
		return out, err
	}
	if err := s.Repo.BumpConfig(ctx, tx); err != nil {
		return out, err
	}
	out.Changed = true
	out.CancelledSlots = cancelled
	audit.Command(0, 0, 0, actorID, 0, "/assign", "applied", map[string]any{"country": out.Code, "player": playerID})
	return out, nil
}

// setCountryActive pauses or resumes NPC calculation for one country without
// changing its owner or its NPC switch.
func (s *Service) SetActive(ctx context.Context, tx pgx.Tx, actorID int64, code string, active bool) error {
	if !slices.Contains(s.Admins, actorID) {
		return ErrForbidden
	}
	code = Normalize(code)
	rows, err := s.Repo.SetCountryActive(ctx, tx, code, active)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrCountryMissing
	}
	return s.Repo.BumpConfig(ctx, tx)
}

// setNPCEnabled flips the administrator switch for a free NPC country. Disabling
// cancels future and prepared slots; enabling never reopens sent or unknown ones.
func (s *Service) SetNPCEnabled(ctx context.Context, tx pgx.Tx, actorID int64, code string, enabled bool) (int64, error) {
	if !slices.Contains(s.Admins, actorID) {
		return 0, ErrForbidden
	}
	code = Normalize(code)
	rows, err := s.Repo.SetNPCEnabled(ctx, tx, code, enabled)
	if err != nil {
		return 0, err
	}
	if rows == 0 {
		return 0, ErrCountryMissing
	}
	var cancelled int64
	if !enabled {
		cancelled, err = s.Repo.CancelPreparedSlots(ctx, tx, code)
		if err != nil {
			return 0, err
		}
	} else if err := s.Repo.ReopenCancelledSlots(ctx, tx, code); err != nil {
		return 0, err
	}
	if err := s.Repo.BumpConfig(ctx, tx); err != nil {
		return 0, err
	}
	audit.Command(0, 0, 0, actorID, 0, "country:npc", "applied", map[string]any{"country": code, "npc_enabled": enabled})
	return cancelled, nil
}

func Normalize(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}
