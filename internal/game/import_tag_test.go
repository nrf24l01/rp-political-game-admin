//go:build integration

package game

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// ImportUploadForTest builds the upload struct the HTTP layer would create
// from a browser form.
func ImportUploadForTest(name string, data []byte, selected []int64) web.ImportUpload {
	return web.ImportUpload{Name: name, Data: data, Selected: selected}
}

// The real import path — ParseTelegramExport → ImportPreview → stored batch →
// RunWebImportLoop — must write the explicit historical sender_tag as is,
// keep an empty sender_tag when the export has none, and never substitute the
// conflicting current getChatMember hint for history.
func TestImportRealPathTagHandling(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))

	// A conflicting current hint for author 711: getChatMember says @now_tag,
	// but the historical record must stay @hist_tag (710) or empty (712).
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.SetTagHint(ctx, tx, 711, "@now_tag")
	}))

	export := []byte(`{"name":"Игра","messages":[
		{"id":900,"type":"message","date":"2024-01-01T10:01:00","from":"Аня","from_id":"user710","sender_tag":"@hist_tag","text":"Германия мобилизует"},
		{"id":901,"type":"message","date":"2024-01-01T10:02:00","from":"Борис","from_id":"user711","text":"Франция отвечает"},
		{"id":902,"type":"message","date":"2024-01-01T10:03:00","from":"Вера","from_id":"user712","text":"Польша наблюдает"}
	]}`)

	// Real preview: parse, dedupe, store the batch. All three chosen manually
	// (the export carries no reliable topic root).
	up, err := g.ImportPreviewOptions(ctx, ImportUploadForTest("result.json", export, []int64{900, 901, 902}))
	testkit.Must(t, err)
	preview := up.(map[string]any)
	if preview["parsed"].(int) != 3 || preview["fresh"].(int) != 3 {
		t.Fatalf("preview wrong: %+v", preview)
	}

	// Real start: flip the stored batch to running.
	testkit.Must(t, g.ImportStart(ctx))

	// Real background loop until the batch is done.
	done := false
	for i := 0; i < 40 && !done; i++ {
		g.importStep(ctx)
		testkit.Must(t, db.QueryRow(ctx,
			`select status='done' from web_import_batch order by created_at desc limit 1`).Scan(&done))
	}
	if !done {
		t.Fatal("import loop did not finish")
	}

	var cases = []struct {
		msg    int64
		author int64
		tag    string
	}{
		{900, 710, "@hist_tag"}, // explicit historical tag kept as is
		{901, 711, ""},          // no sender_tag: stays empty despite the conflicting current hint
		{902, 712, ""},          // no sender_tag at all
	}
	for _, c := range cases {
		var author int64
		var tag string
		testkit.Must(t, db.QueryRow(ctx,
			`select author_id, sender_tag from pub_revision where msg_id=$1 and origin='import'`, c.msg).
			Scan(&author, &tag))
		if author != c.author {
			t.Fatalf("msg %d author %d, want %d", c.msg, author, c.author)
		}
		if tag != c.tag {
			t.Fatalf("msg %d sender_tag %q, want %q (current hint must not leak into history)", c.msg, tag, c.tag)
		}
	}

	// The current hint survives separately and is offered to the model only
	// through current_tag_hint on later context reads.
	var hint string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (err error) {
		hint, err = g.repo.TagHint(ctx, tx, 711)
		return err
	}))
	if hint != "@now_tag" {
		t.Fatalf("current hint lost: %q", hint)
	}

	// The batch JSON must have carried the tags unchanged: the historical one
	// explicit, the others empty.
	var batch struct {
		Items []TgMessage `json:"items"`
	}
	var raw []byte
	testkit.Must(t, db.QueryRow(ctx,
		`select items from web_import_batch order by created_at desc limit 1`).Scan(&raw))
	testkit.Must(t, json.Unmarshal(raw, &batch))
	tags := map[int64]string{}
	for _, m := range batch.Items {
		tags[m.ID] = m.AuthorTag
	}
	if tags[900] != "@hist_tag" || tags[901] != "" || tags[902] != "" {
		t.Fatalf("batch JSON lost or altered tags: %v", tags)
	}
}
