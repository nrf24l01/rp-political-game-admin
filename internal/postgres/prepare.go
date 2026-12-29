package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Counters is the version tuple checked before a job is prepared or accepted.
type Counters struct {
	Head, Generation, Ready, Access, Config int64
	Day                                     string
}

func (r *Repo) Counters(ctx context.Context, tx pgx.Tx) (Counters, error) {
	var c Counters
	err := tx.QueryRow(ctx, `select head,generation,ready,access_revision,config_revision,game_day::text from game where id=1`).
		Scan(&c.Head, &c.Generation, &c.Ready, &c.Access, &c.Config, &c.Day)
	return c, err
}

// Ready returns the ready counter alone: the world projection the battle
// calculation pins its context to.
func (r *Repo) Ready(ctx context.Context, tx pgx.Tx) (int64, error) {
	var ready int64
	err := tx.QueryRow(ctx, `select ready from game where id=1`).Scan(&ready)
	return ready, err
}
