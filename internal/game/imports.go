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
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

const (
	maxImportItems = 10000
	maxImportBytes = 8 << 20
)

// ErrConflict reports an imported message ID whose stored body differs. It is
// never treated as a silent duplicate.
var ErrConflict = errors.New("import_conflict")

type importItem struct {
	MsgID  int64     `json:"msg_id"`
	Author int64     `json:"author"`
	Date   time.Time `json:"date"`
	Text   string    `json:"text"`
}

type importFile struct {
	Items []importItem
	Hash  string
}

// importPath is fixed relative to the scenario. A path is never taken from a
// Telegram message. The local override is checked first so an operator import
// survives updates; the tracked public example lives in tests/testdata.
func (g *Game) importPath() string {
	dir := filepath.Dir(g.Config.Scenario)
	local := filepath.Join(dir, "local", "import.json")
	if _, err := os.Stat(local); err == nil {
		return local
	}
	return filepath.Join(dir, "import.json")
}

// readImport parses the file outside the game lock, with a size limit before
// decoding and a content hash for diagnostics.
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

// isImportCommand tells Handle to read the file before taking the game lock.
func isImportCommand(text string, private bool) bool {
	if !private {
		return false
	}
	name := commandName(text)
	return name == "/import_preview" || name == "/import_commit"
}

// existingMessages performs one batched lookup for the whole import batch.
func (g *Game) existingMessages(ctx context.Context, tx pgx.Tx, items []importItem) (map[int64]bool, error) {
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.MsgID)
	}
	return g.repo.ExistingMessages(ctx, tx, ids)
}

// importPreview counts new and duplicate messages with one database read.
func (g *Game) importPreview(ctx context.Context, tx pgx.Tx, f *importFile) (fresh, duplicate int, err error) {
	existing, err := g.existingMessages(ctx, tx, f.Items)
	if err != nil {
		return 0, 0, err
	}
	for _, it := range f.Items {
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

// importCommit re-checks overlaps inside the transaction and aborts the whole
// batch on a content conflict. A partial import is never left behind.
func (g *Game) importCommit(ctx context.Context, tx pgx.Tx, f *importFile, hash string) (int, error) {
	if hash != "" && hash != f.Hash {
		return 0, errors.New("import_changed")
	}
	existing, err := g.existingMessages(ctx, tx, f.Items)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, it := range f.Items {
		if existing[it.MsgID] {
			body, err := g.repo.LastPostBody(ctx, tx, it.MsgID)
			if err != nil {
				return 0, err
			}
			if body != it.Text {
				return 0, fmt.Errorf("%w: msg=%d", ErrConflict, it.MsgID)
			}
			continue
		}
		if err := g.appendPost(ctx, tx, Post{ID: it.MsgID, User: it.Author, Body: it.Text, Origin: "import", Sent: it.Date}); err != nil {
			return 0, err
		}
		count++
	}
	audit.Command(0, 0, 0, g.Config.Admin, 0, "/import_commit", "applied", map[string]any{"items": count, "hash": f.Hash})
	return count, nil
}

// ImportPreview is the synchronous helper used by tests and tooling. It reads
// the file before opening the transaction.
func (g *Game) ImportPreview(ctx context.Context) (fresh, duplicate int, hash string, err error) {
	f, err := g.readImport()
	if err != nil {
		return 0, 0, "", err
	}
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		var e error
		fresh, duplicate, e = g.importPreview(ctx, tx, f)
		return e
	})
	return fresh, duplicate, f.Hash, err
}

// ImportCommit is the synchronous helper used by tests and tooling.
func (g *Game) ImportCommit(ctx context.Context, hash string) (int, error) {
	f, err := g.readImport()
	if err != nil {
		return 0, err
	}
	var count int
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		var e error
		count, e = g.importCommit(ctx, tx, f, hash)
		return e
	})
	return count, err
}
