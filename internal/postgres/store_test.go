//go:build integration

package postgres

import (
	"os"
	"testing"
)

func TestMigrations(t *testing.T) {
	for range 2 {
		p, err := Open(t.Context(), os.Getenv("TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		var n int
		err = p.QueryRow(t.Context(), "select count(*) from job").Scan(&n)
		p.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}
