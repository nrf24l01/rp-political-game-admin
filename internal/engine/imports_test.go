package engine_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// forbidden lists packages the engine process must never import: it owns no
// database and sends no user message by itself (docs/refactoring.md §6.2).
var forbidden = []string{
	"database/sql",
	"internal/postgres",
	"internal/telegram",
	"internal/game",
}

// TestNoStorageOrDeliveryImports walks the engine tree, including test files, so
// a stray adapter cannot slip in through a helper.
func TestNoStorageOrDeliveryImports(t *testing.T) {
	root := "."
	files := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		files++
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			for _, banned := range forbidden {
				if imported == banned || strings.HasSuffix(imported, "/"+banned) {
					t.Errorf("%s imports %s", path, imported)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 10 {
		t.Fatalf("only %d engine files scanned", files)
	}
}
