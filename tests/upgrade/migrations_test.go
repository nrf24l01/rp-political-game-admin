//go:build upgrade

// Package upgrade verifies that forward migrations reach the same schema from
// released legacy variants and never destroy user rows.
package upgrade

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func seed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `insert into game(id,tg_chat,events_thread,admin_user,tz,game_day,config)
		values(1,-100,0,900,'UTC','1936-06-01','{"version":"1.0"}')`)
	testkit.Must(t, err)
	_, err = pool.Exec(ctx, `insert into country(game_id,code,title,player_id,npc_order,active,npc_enabled)
		values(1,'ES','Испания',null,1,true,false),(1,'PT','Португалия',null,2,true,true),(1,'GB','Британия',101,null,true,true)`)
	testkit.Must(t, err)
}

func reopen(t *testing.T, dsn string) error {
	t.Helper()
	p, err := postgres.Open(t.Context(), dsn)
	if p != nil {
		p.Close()
	}
	return err
}

func columnType(t *testing.T, pool *pgxpool.Pool) (string, string) {
	t.Helper()
	var kind, def string
	err := pool.QueryRow(context.Background(), `select data_type,coalesce(column_default,'')
		from information_schema.columns
		where table_schema=current_schema() and table_name='country' and column_name='npc_enabled'`).Scan(&kind, &def)
	testkit.Must(t, err)
	return kind, def
}

func TestLegacyWithoutColumn(t *testing.T) {
	pool, dsn := testkit.Database(t)
	seed(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `alter table country drop column npc_enabled`)
	testkit.Must(t, err)
	_, err = pool.Exec(ctx, `delete from goose_db_version where version_id in (2,3,4,5)`)
	testkit.Must(t, err)

	if err := reopen(t, dsn); err != nil {
		t.Fatal(err)
	}
	if err := reopen(t, dsn); err != nil {
		t.Fatalf("second start is not repeatable: %v", err)
	}
	kind, def := columnType(t, pool)
	if kind != "boolean" || !strings.Contains(def, "true") {
		t.Fatalf("column type=%s default=%s", kind, def)
	}
	var n int
	testkit.Must(t, pool.QueryRow(ctx, `select count(*) from country where npc_enabled`).Scan(&n))
	if n != 3 {
		t.Fatalf("default true not applied: %d", n)
	}
}

func TestExistingFalseIsPreserved(t *testing.T) {
	pool, dsn := testkit.Database(t)
	seed(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `delete from goose_db_version where version_id in (2,3,4,5)`)
	testkit.Must(t, err)
	_, err = pool.Exec(ctx, `update country set npc_enabled=false where code='PT'`)
	testkit.Must(t, err)

	if err := reopen(t, dsn); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	testkit.Must(t, pool.QueryRow(ctx, `select npc_enabled from country where code='PT'`).Scan(&enabled))
	if enabled {
		t.Fatal("a disabled NPC was re-enabled by the migration")
	}
	// IDs and owners survive as rows, not only as counts.
	var player int64
	testkit.Must(t, pool.QueryRow(ctx, `select player_id from country where code='GB'`).Scan(&player))
	if player != 101 {
		t.Fatalf("owner changed: %d", player)
	}
}

func TestIncompatibleTypeStops(t *testing.T) {
	pool, dsn := testkit.Database(t)
	seed(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `alter table country alter column npc_enabled type text using npc_enabled::text`)
	testkit.Must(t, err)
	_, err = pool.Exec(ctx, `delete from goose_db_version where version_id in (2,3,4,5)`)
	testkit.Must(t, err)

	err = reopen(t, dsn)
	if err == nil || !strings.Contains(err.Error(), "incompatible_schema") {
		t.Fatalf("incompatible type was not stopped: %v", err)
	}
}

func TestNewInstallRepeats(t *testing.T) {
	pool, dsn := testkit.Database(t)
	_ = pool
	for i := 0; i < 2; i++ {
		if err := reopen(t, dsn); err != nil {
			t.Fatalf("repeat %d: %v", i, err)
		}
	}
}

func TestLegacyMissingTablesAndIndexes(t *testing.T) {
	pool, dsn := testkit.Database(t)
	seed(t, pool)
	ctx := context.Background()
	for _, stmt := range []string{
		`drop table if exists ui_state`,
		`drop table if exists action`,
		`drop table if exists assistant`,
		`drop table if exists excluded_thread`,
		`drop table if exists thread_name`,
		`drop index if exists latest_rev`,
		`drop index if exists job_running`,
		`drop index if exists slot_due`,
		`delete from goose_db_version where version_id in (2,3,4,5)`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := reopen(t, dsn); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ui_state", "action", "assistant", "excluded_thread", "thread_name"} {
		var n int
		if err := pool.QueryRow(ctx, `select count(*) from information_schema.tables
			where table_schema=current_schema() and table_name=$1`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s not recreated: %v", table, err)
		}
	}
	for _, idx := range []string{"latest_rev", "job_running", "slot_due"} {
		var n int
		if err := pool.QueryRow(ctx, `select count(*) from pg_indexes
			where schemaname=current_schema() and indexname=$1`, idx).Scan(&n); err != nil || n != 1 {
			t.Fatalf("index %s not recreated: %v", idx, err)
		}
	}
}

func TestConcurrentStartsSerialize(t *testing.T) {
	_, dsn := testkit.Database(t)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- reopen(t, dsn) }()
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent start: %v", err)
		}
	}
}
