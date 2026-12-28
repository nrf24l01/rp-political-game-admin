// Package secrets owns restricted notes and arbiter notes.
package secrets

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

var (
	ErrInvalid   = jobs.ErrInvalid
	ErrForbidden = errors.New("forbidden")
)

// Service creates restricted and arbiter notes with one rights check.
type Service struct {
	Repo *postgres.Repo
	// Admins lists trusted hosts; the primary owner is first.
	Admins []int64
}

// Created is a stored secret with the resolved audience.
type Created struct {
	NoteID   string
	Audience []int64
	Until    string
}

// Create stores a secret for the given countries and explicit users.
func (s *Service) Create(ctx context.Context, tx pgx.Tx, actor int64, countries []string, users []int64, until, body string) (Created, error) {
	var out Created
	if !slices.Contains(s.Admins, actor) {
		return out, ErrForbidden
	}
	if len(countries) == 0 || strings.TrimSpace(body) == "" {
		return out, ErrInvalid
	}
	day, err := s.Repo.Day(ctx, tx)
	if err != nil {
		return out, err
	}
	if until != "" {
		if _, err := time.Parse("2006-01-02", until); err != nil || until <= day {
			return out, ErrInvalid
		}
	}
	var end *string
	if until != "" {
		end = &until
	}
	aud := append([]int64{}, s.Admins...)
	aud = append(aud, users...)
	players, err := s.Repo.PlayerCountries(ctx, tx, countries)
	if err != nil {
		return out, err
	}
	aud = append(aud, players...)
	id := uuid.NewString()
	if err := s.Repo.AddSecret(ctx, tx, id, day, end, aud, countries, body); err != nil {
		return out, err
	}
	audit.Secret(id, 1, "created", countries, len(aud), day, until, false)
	if err := s.Repo.BumpAccess(ctx, tx); err != nil {
		return out, err
	}
	metrics.Secrets.WithLabelValues("created").Inc()
	out.NoteID, out.Audience, out.Until = id, aud, until
	return out, nil
}

// CreateNote stores an arbiter note for a battle and returns its round.
func (s *Service) CreateNote(ctx context.Context, tx pgx.Tx, actor int64, battleNo int64, body string) (int, error) {
	if !slices.Contains(s.Admins, actor) {
		return 0, ErrForbidden
	}
	if strings.TrimSpace(body) == "" {
		return 0, ErrInvalid
	}
	round, pa, pb, err := s.Repo.BattleParties(ctx, tx, battleNo)
	if err != nil {
		return 0, ErrInvalid
	}
	var parties []string
	if pa != nil {
		parties = append(parties, *pa)
	}
	if pb != nil {
		parties = append(parties, *pb)
	}
	day, err := s.Repo.Day(ctx, tx)
	if err != nil {
		return 0, err
	}
	id := uuid.NewString()
	if err := s.Repo.AddNote(ctx, tx, id, day, append([]int64{}, s.Admins...), body, parties); err != nil {
		return 0, err
	}
	audit.Secret(id, 1, "note_created", parties, 1, day, "", true)
	if err := s.Repo.BumpAccess(ctx, tx); err != nil {
		return 0, err
	}
	return round, nil
}

// AudienceNames renders audience IDs for a confirmation message.
func AudienceNames(ids []int64) string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, strconv.FormatInt(id, 10))
	}
	return strings.Join(names, ", ")
}
