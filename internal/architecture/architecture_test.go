// Package architecture guards the documented dependency directions.
package architecture

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const module = "github.com/nrf24l01/rp-political-game-admin/"

func packages(t *testing.T) map[string][]string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	err = filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		pkg := module + filepath.ToSlash(filepath.Dir(rel))
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			out[pkg] = append(out[pkg], strings.Trim(imp.Path.Value, `"`))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func forbidden(imports []string, prefixes ...string) []string {
	var bad []string
	for _, imp := range imports {
		for _, p := range prefixes {
			if imp == p || strings.HasPrefix(imp, p+"/") {
				bad = append(bad, imp)
			}
		}
	}
	return bad
}

func TestDependencyDirections(t *testing.T) {
	for pkg, imports := range packages(t) {
		var rules []string
		switch {
		case pkg == module+"internal/domain":
			rules = []string{"github.com/jackc/pgx", "github.com/nats-io", "github.com/cloudwego/eino", module + "internal/telegram", module + "internal/postgres"}
		case strings.HasPrefix(pkg, module+"internal/engine"):
			rules = []string{"github.com/jackc/pgx", module + "internal/postgres", module + "internal/telegram", "database/sql"}
		case strings.HasPrefix(pkg, module+"internal/telegram"):
			rules = []string{"github.com/jackc/pgx", module + "internal/postgres", "database/sql"}
		}
		if bad := forbidden(imports, rules...); len(bad) > 0 {
			t.Errorf("%s imports forbidden %v", strings.TrimPrefix(pkg, module), bad)
		}
	}
}

func TestTelegramHandlersContainNoSQL(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"internal/game/router.go", "internal/game/ui.go", "internal/game/countries.go", "internal/game/imports.go"} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		for _, marker := range []string{"tx.Query(", "tx.QueryRow(", "tx.Exec(", "g.DB.Query", "g.DB.Exec"} {
			if strings.Contains(body, marker) {
				t.Errorf("%s still contains %q; move the statement into internal/postgres", name, marker)
			}
		}
	}
}
