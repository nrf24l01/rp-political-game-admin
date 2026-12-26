package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pool is the subset of pgx used by operational queries that run outside an
// explicit transaction. *pgxpool.Pool implements it.
type Pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Repo is the database adapter. Every SQL statement of the application lives in
// this package; callers receive typed values or pgx errors and never build SQL.
type Repo struct {
	pool *pgxpool.Pool
}

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// Pool exposes the underlying pool for health probes and integration tests.
func (r *Repo) Pool() *pgxpool.Pool { return r.pool }

// InTx runs fn in one transaction after taking the single game row lock. The
// lock order everywhere is: game, job, then domain rows. No network call and no
// file read happens inside.
func (r *Repo) InTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "select id from game where id=1 for update"); err != nil {
			return err
		}
		return fn(tx)
	})
}

// IsNoRows reports a genuinely missing row. It must not be confused with a
// database failure.
func IsNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
