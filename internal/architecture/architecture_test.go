// Package architecture guards the documented dependency directions and the
// storage boundary. It inspects every Go package, not a hand-picked file list.
package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const module = "github.com/nrf24l01/rp-political-game-admin/"

type pkg struct {
	path    string // repo-relative directory
	name    string // import path
	imports []string
	files   []string
}

func packages(t *testing.T) []pkg {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	byDir := map[string]*pkg{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "bin" || d.Name() == ".tools" || d.Name() == "1936-agent") {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.Contains(path, string(filepath.Separator)+"docs"+string(filepath.Separator)) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if !strings.HasPrefix(filepath.ToSlash(rel), "internal/") && !strings.HasPrefix(filepath.ToSlash(rel), "cmd/") {
			return nil
		}
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(filepath.Dir(rel))
		p := byDir[dir]
		if p == nil {
			p = &pkg{path: dir, name: module + dir}
			byDir[dir] = p
		}
		p.files = append(p.files, path)
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			p.imports = append(p.imports, strings.Trim(imp.Path.Value, `"`))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]pkg, 0, len(byDir))
	for _, p := range byDir {
		out = append(out, *p)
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
	for _, p := range packages(t) {
		var rules []string
		switch {
		case p.path == "internal/domain":
			rules = []string{"github.com/jackc/pgx", "github.com/nats-io",
				"github.com/cloudwego/eino", module + "internal/telegram",
				module + "internal/postgres", module + "internal/game"}
		case strings.HasPrefix(p.path, "internal/engine"):
			rules = []string{"github.com/jackc/pgx", module + "internal/postgres",
				module + "internal/telegram", module + "internal/game", "database/sql"}
		case strings.HasPrefix(p.path, "internal/telegram"):
			rules = []string{"github.com/jackc/pgx", module + "internal/postgres",
				module + "internal/game", "database/sql"}
		case strings.HasPrefix(p.path, "internal/game/"):
			// Module packages must not depend on the Telegram wire DTOs, views
			// or ready-made button texts. Delivery adapters use narrow ports.
			rules = []string{module + "internal/telegram/client", module + "internal/telegram/views"}
		}
		if bad := forbidden(p.imports, rules...); len(bad) > 0 {
			t.Errorf("%s imports forbidden %v", strings.TrimPrefix(p.name, module), bad)
		}
	}
}

var sqlStatement = regexp.MustCompile(`(?is)\b(select\s+.{0,400}?\s+from|insert\s+into|update\s+\w+\s+set|delete\s+from)\b`)

// TestNoSQLOutsidePostgres makes the storage boundary a structural property:
// SQL text may only live in internal/postgres.
func TestNoSQLOutsidePostgres(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packages(t) {
		if strings.HasPrefix(p.path, "internal/postgres") {
			continue
		}
		for _, file := range p.files {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if loc := sqlStatement.FindIndex(raw); loc != nil {
				rel, _ := filepath.Rel(root, file)
				t.Errorf("%s contains SQL text near byte %d; move it to internal/postgres", rel, loc[0])
			}
		}
	}
}

// TestPostsgresIsTheOnlySQLPackage also checks generated helpers are not reused
// elsewhere.
func TestExecCallsOutsidePostgres(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`\.(Query|QueryRow|Exec)\(`)
	for _, p := range packages(t) {
		if strings.HasPrefix(p.path, "internal/postgres") || p.path == "internal/testkit" {
			continue
		}
		for _, file := range p.files {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			// Only database-shaped receivers matter. Capture the receiver line.
			for i, line := range strings.Split(string(raw), "\n") {
				if !re.MatchString(line) {
					continue
				}
				if strings.Contains(line, "pool") || strings.Contains(line, "DB") || strings.Contains(line, "tx") ||
					strings.Contains(line, "Repo") || strings.Contains(line, "Queries") {
					rel, _ := filepath.Rel(root, file)
					t.Errorf("%s:%d uses a database receiver outside internal/postgres: %s", rel, i+1, strings.TrimSpace(line))
				}
			}
		}
	}
}

var _ = ast.File{}

// TestTelegramDTOConfinement allows Bot API DTOs only in the wire adapter and
// the root inbound adapter; operation packages must use narrow ports.
func TestTelegramDTOConfinement(t *testing.T) {
	for _, p := range packages(t) {
		if len(forbidden(p.imports, module+"internal/telegram")) == 0 {
			continue
		}
		allowed := p.path == "internal/game" || strings.HasPrefix(p.path, "internal/telegram") ||
			p.path == "cmd" || strings.HasPrefix(p.path, "cmd/")
		if !allowed {
			t.Errorf("%s imports Telegram DTOs", strings.TrimPrefix(p.name, module))
		}
	}
}
