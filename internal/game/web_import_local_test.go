//go:build integration

// Opt-in local check of the whole web-import pipeline against the user's
// local export. Run with:
//
//	TEST_DATABASE_URL=... RP_IMPORT_LOCAL_TEST=1 make integration
//
// and only then: it reads ../../test-data/result.json (never committed),
// masks every author id and display name before the data touches anything,
// and works on a throwaway schema. No Telegram or LLM calls happen here.
package game

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

const localEventsThread int64 = 20

// maskAuthors replaces real user ids and display names with stable synthetic
// pseudonyms (one pseudonym per author) and masks @mentions and t.me links in
// every text so no personal data reaches the database, logs or test output.
// Nothing from the file is ever printed.
func maskAuthors(t *testing.T, raw []byte) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	// One pseudonym per author id and per display name, stable across the
	// whole export.
	ids := map[string]string{}
	names := map[string]string{}
	pseudonym := func(m map[string]any, key string, store map[string]string, prefix string) {
		v, ok := m[key].(string)
		if !ok || v == "" {
			return
		}
		if _, seen := store[v]; !seen {
			store[v] = fmt.Sprintf("%s%03d", prefix, len(store)+1)
		}
		m[key] = store[v]
	}
	msgs, _ := doc["messages"].([]any)
	for i, mv := range msgs {
		m, ok := mv.(map[string]any)
		if !ok {
			continue
		}
		pseudonym(m, "from_id", ids, "user9")
		pseudonym(m, "actor_id", ids, "user9")
		pseudonym(m, "from", names, "Автор ")
		pseudonym(m, "actor", names, "Автор ")
		if _, has := m["from_id"]; has && m["from_id"] == "" {
			m["from_id"] = "user9" + fmt.Sprintf("%03d", i+900)
		}
		if _, has := m["from"]; has && m["from"] == "" {
			m["from"] = fmt.Sprintf("Автор %d", i+900)
		}
		m["text"] = maskMessageText(m["text"])
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// maskMessageText rewrites @mentions and t.me links: a plain string or an
// array of strings and {type,text} entities. It returns the new value.
var mentionLike = regexp.MustCompile(`(@[A-Za-z0-9_]{3,})|(t\.me/\S+)|((?:https?://)\S+)`)

func maskMessageText(v any) any {
	replace := func(s string) string {
		return mentionLike.ReplaceAllString(s, "[упоминание]")
	}
	switch t := v.(type) {
	case string:
		return replace(t)
	case []any:
		for i, part := range t {
			switch p := part.(type) {
			case string:
				t[i] = replace(p)
			case map[string]any:
				if txt, ok := p["text"].(string); ok {
					p["text"] = replace(txt)
				}
			}
		}
		return v
	}
	return v
}

func loadLocalExport(t *testing.T) []byte {
	t.Helper()
	if os.Getenv("RP_IMPORT_LOCAL_TEST") == "" {
		t.Skip("opt-in: set RP_IMPORT_LOCAL_TEST=1 to run against test-data/result.json")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "test-data", "result.json"))
	if err != nil {
		t.Skipf("no local export: %v", err)
	}
	return maskAuthors(t, raw)
}

func runImportSteps(ctx context.Context, t *testing.T, g *Game, total int) {
	t.Helper()
	for i := 0; i < total/25+10; i++ {
		if g.importStep(ctx) {
			return
		}
		st, err := g.ImportState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s := st.(*struct {
			ID     string `json:"id,omitempty"`
			Status string `json:"status"`
			Total  int    `json:"total"`
			Done   int    `json:"done"`
			Error  string `json:"error,omitempty"`
		})
		if s.Done > s.Total || s.Error != "" {
			t.Fatalf("progress wrong: %+v", s)
		}
	}
	t.Fatal("import step loop did not finish")
}

func TestWebImportLocalFile(t *testing.T) {
	raw := loadLocalExport(t)
	ctx := t.Context()
	p, _ := testkit.Database(t)
	g, err := New(p, nil, Config{Admin: 1, TZ: "UTC", Scenario: "../../data/scenario.json"})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.BindGroup(ctx, tx, 1, localEventsThread)
	}))

	// 1. Upload + preview on the real (masked) file.
	preview, err := g.ImportPreviewOptions(ctx, web.ImportUpload{Name: "local", Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	pv := preview.(map[string]any)
	parsed := pv["parsed"].(int)
	selected := pv["selected"].(int)
	// The chosen subset must be far smaller than the whole export and never
	// include the rival topics without an explicit selection.
	if parsed <= 100 || selected <= 10 || selected >= parsed {
		t.Fatalf("preview counts wrong: parsed=%d selected=%d", parsed, selected)
	}

	// 2. Start and drain: progress counts only chosen messages.
	if err := g.ImportStart(ctx); err != nil {
		t.Fatal(err)
	}
	runImportSteps(ctx, t, g, selected)
	st, err := g.ImportState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*struct {
		ID     string `json:"id,omitempty"`
		Status string `json:"status"`
		Total  int    `json:"total"`
		Done   int    `json:"done"`
		Error  string `json:"error,omitempty"`
	})
	if s.Status != "done" || s.Total != selected || s.Done != selected {
		t.Fatalf("final state wrong: %+v (selected=%d)", s, selected)
	}

	// 3. Events landed in the chronicle with masked authors only.
	var stored int
	var foreign int
	testkit.Must(t, p.QueryRow(ctx, `select count(*) from pub_revision where origin='import' and rev=1`).Scan(&stored))
	testkit.Must(t, p.QueryRow(ctx, `select count(*) from pub_revision where origin='import' and (author_id is null or author_id < 9000)`).Scan(&foreign))
	if stored != selected {
		t.Fatalf("stored %d events, want %d", stored, selected)
	}
	if foreign != 0 {
		t.Fatalf("unmasked authors leaked: %d", foreign)
	}

	// 4. Re-import of the same file is a no-op: duplicates are recognised,
	// nothing new is written.
	preview2, err := g.ImportPreviewOptions(ctx, web.ImportUpload{Name: "local", Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	pv2 := preview2.(map[string]any)
	if pv2["fresh"].(int) != 0 || pv2["duplicate"].(int) != selected {
		t.Fatalf("re-preview wrong: %+v (selected=%d)", pv2, selected)
	}
	if err := g.ImportStart(ctx); err != nil {
		t.Fatal(err)
	}
	runImportSteps(ctx, t, g, selected)
	var stored2 int
	testkit.Must(t, p.QueryRow(ctx, `select count(*) from pub_revision where origin='import' and rev=1`).Scan(&stored2))
	if stored2 != selected {
		t.Fatalf("re-import duplicated revisions: %d", stored2)
	}

	// 5. Without an explicit selection a range that holds only non-topic
	// messages must fail with a clear error instead of silently picking
	// another thread.
	msgs, err := ParseTelegramExport(raw, localEventsThread, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	outside := int64(0)
	for _, m := range msgs {
		if !m.InTopic {
			outside = m.ID
			break
		}
	}
	if outside == 0 {
		t.Skip("export holds only topic messages")
	}
	_, err = g.ImportPreviewOptions(ctx, web.ImportUpload{Name: "local", Data: raw,
		Boundaries: fmt.Sprintf("%d-%d", outside, outside)})
	if err == nil {
		t.Fatal("expected a clear error for a range with no chosen messages")
	}
	if want := "нет выбранных сообщений"; !strings.Contains(err.Error(), want) {
		t.Fatalf("unclear error %q, want mention of %q", err, want)
	}
}
