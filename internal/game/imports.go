package game

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/administration"
)

const (
	maxImportItems = 10000
	maxImportBytes = 8 << 20
)

type importItem = administration.Item

var (
	ErrConflict      = administration.ErrConflict
	ErrImportChanged = errors.New("import_changed")
	errImportInvalid = errors.New("invalid_import")
)

type importFile struct {
	Items []importItem
	Hash  string
}

func (g *Game) importPath() string {
	dir := filepath.Dir(g.Config.Scenario)
	local := filepath.Join(dir, "local", "import.json")
	if _, err := os.Stat(local); err == nil {
		return local
	}
	return filepath.Join(dir, "import.json")
}

func (g *Game) readImport() (*importFile, error) {
	fh, err := os.Open(g.importPath())
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	raw, err := io.ReadAll(io.LimitReader(fh, maxImportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxImportBytes {
		return nil, errors.New("import_too_large")
	}
	out := &importFile{}
	if err := json.Unmarshal(raw, &out.Items); err != nil {
		return nil, errors.New("invalid_import")
	}
	if len(out.Items) > maxImportItems {
		return nil, errors.New("import_too_large")
	}
	for i, it := range out.Items {
		if it.MsgID <= 0 || it.Text == "" {
			return nil, fmt.Errorf("invalid_import_item:%d", i)
		}
	}
	sum := sha256.Sum256(raw)
	out.Hash = hex.EncodeToString(sum[:])
	return out, nil
}

func isImportCommand(text string, private bool) bool {
	if !private {
		return false
	}
	name := commandName(text)
	return name == "/import_preview" || name == "/import_commit"
}

func (g *Game) importPreview(ctx context.Context, tx pgx.Tx, f *importFile) (fresh, duplicate int, err error) {
	return g.admin.Preview(ctx, tx, f.Items)
}

func (g *Game) importCommit(ctx context.Context, tx pgx.Tx, user int64, f *importFile, hash string) (int, error) {
	previewed, err := g.repo.TakeImportPreview(ctx, tx, user)
	if err != nil || previewed == "" || previewed != f.Hash {
		return 0, ErrImportChanged
	}
	if hash != "" && hash != f.Hash {
		return 0, ErrImportChanged
	}
	return g.admin.Commit(ctx, tx, f.Items, f.Hash, func(ctx context.Context, tx pgx.Tx, id, author int64, body string, sent time.Time) error {
		return g.appendPost(ctx, tx, Post{ID: id, User: author, Body: body, Origin: "import", Sent: sent})
	})
}

func (g *Game) ImportPreviewCmd(ctx context.Context) (fresh, duplicate int, hash string, err error) {
	f, err := g.readImport()
	if err != nil {
		return 0, 0, "", err
	}
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		var e error
		fresh, duplicate, e = g.importPreview(ctx, tx, f)
		if e == nil {
			e = g.repo.SaveImportPreview(ctx, tx, g.Config.Admin, f.Hash)
		}
		return e
	})
	return fresh, duplicate, f.Hash, err
}

func (g *Game) ImportCommitCmd(ctx context.Context, hash string) (int, error) {
	f, err := g.readImport()
	if err != nil {
		return 0, err
	}
	var count int
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		var e error
		count, e = g.importCommit(ctx, tx, g.Config.Admin, f, hash)
		return e
	})
	return count, err
}
