// Package administration owns imports and calendar changes.
package administration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

// ErrConflict reports an imported ID whose stored body differs.
var ErrConflict = errors.New("import_conflict")

// Item is one imported public message.
type Item struct {
	MsgID  int64     `json:"msg_id"`
	Author int64     `json:"author"`
	Date   time.Time `json:"date"`
	Text   string    `json:"text"`
}

// Service owns import verification and the game calendar.
type Service struct {
	Repo *postgres.Repo
	// Admins lists trusted hosts; used only for audit attribution.
	Admins []int64
}

// Preview counts new and duplicate items with one batched query.
func (s *Service) Preview(ctx context.Context, tx pgx.Tx, items []Item) (fresh, duplicate int, err error) {
	existing, err := s.Existing(ctx, tx, items)
	if err != nil {
		return 0, 0, err
	}
	for _, it := range items {
		if existing[it.MsgID] {
			duplicate++
			metrics.ImportMessages.WithLabelValues("duplicate").Inc()
		} else {
			fresh++
			metrics.ImportMessages.WithLabelValues("new").Inc()
		}
	}
	return fresh, duplicate, nil
}

func (s *Service) Existing(ctx context.Context, tx pgx.Tx, items []Item) (map[int64]bool, error) {
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.MsgID)
	}
	return s.Repo.ExistingMessages(ctx, tx, ids)
}

// Commit stores a whole batch atomically. A content conflict aborts everything.
// append is the chronicle writer supplied by the composition root.
func (s *Service) Commit(ctx context.Context, tx pgx.Tx, items []Item, hash string, appendPost func(context.Context, pgx.Tx, int64, int64, string, time.Time) error) (int, error) {
	existing, err := s.Existing(ctx, tx, items)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, it := range items {
		if existing[it.MsgID] {
			body, err := s.Repo.LastPostBody(ctx, tx, it.MsgID)
			if err != nil {
				return 0, err
			}
			if body != it.Text {
				return 0, fmt.Errorf("%w: msg=%d", ErrConflict, it.MsgID)
			}
			continue
		}
		if err := appendPost(ctx, tx, it.MsgID, it.Author, it.Text, it.Date); err != nil {
			return 0, err
		}
		count++
	}
	audit.Command(0, 0, 0, s.Admins[0], 0, "/import_commit", "applied", map[string]any{"items": count, "hash": hash})
	return count, nil
}

// SetDay updates the calendar and rebuilds the projection atomically.
func (s *Service) SetDay(ctx context.Context, tx pgx.Tx, day string, rebuild func(context.Context, pgx.Tx, int64) error) error {
	head, err := s.Repo.SetDay(ctx, tx, day)
	if err != nil {
		return err
	}
	return rebuild(ctx, tx, head)
}
