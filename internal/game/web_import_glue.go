// Web import pipeline: upload a Telegram Desktop result.json from the
// browser, preview it, keep the prepared batch and commit it in portions so
// the existing extraction chain runs in the background with progress, pause
// and resume. No Telegram publications happen here.
package game

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/administration"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// ImportPreview parses the export, applies boundaries, dedups against the
// database and stores the prepared batch for later confirmation.
func (g *Game) ImportPreview(ctx context.Context, name string, data []byte) (any, error) {
	return g.ImportPreviewOptions(ctx, web.ImportUpload{Name: name, Data: data})
}

// ImportPreviewOptions is the full variant used by the HTTP layer with
// manual boundaries and a hand-picked id list.
func (g *Game) ImportPreviewOptions(ctx context.Context, up web.ImportUpload) (any, error) {
	if len(up.Data) == 0 || len(up.Data) > 16<<20 {
		return nil, errUser("файл пустой или больше 16 МБ")
	}
	var fromID, toID int64
	if up.Boundaries != "" {
		a, b, err0 := ParseImportBoundaries(up.Boundaries)
		if err0 != nil {
			return nil, errUser("не удалось разобрать границы: " + err0.Error())
		}
		fromID, toID = a, b
	}
	// The source topic may be named by a link to any of its messages: the
	// link carries the topic id even when the topic root is absent from the
	// export. An explicit anchor replaces the registered «События» topic.
	var anchorTopic int64
	if up.Topic != "" {
		t, err0 := ParseImportTopicLink(up.Topic)
		if err0 != nil {
			return nil, errUser("не удалось разобрать ссылку топика: нужна ссылка на любое сообщение топика (t.me/<группа>/<топик>/<сообщение>)")
		}
		anchorTopic = t
	}
	var eventsThread int64
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		st, err := g.repo.State(ctx, tx)
		if err != nil {
			return err
		}
		eventsThread = st.Events
		return nil
	})
	if err != nil {
		return nil, err
	}
	msgs, err := ParseTelegramExport(up.Data, eventsThread, anchorTopic, fromID, toID)
	if err != nil {
		return nil, errUser("не удалось разобрать result.json: " + err.Error())
	}
	if len(msgs) == 0 {
		return nil, errUser("в экспорте нет подходящих сообщений")
	}
	chosen := importChosen(msgs, up.Selected)
	if len(chosen) == 0 {
		return nil, errUser("нет выбранных сообщений: надёжной ветки «События» в границах не найдено, " +
			"укажите границы или отметьте сообщения вручную")
	}
	items := make([]administration.Item, 0, len(chosen))
	byID := make(map[int64]TgMessage, len(msgs))
	for _, m := range msgs {
		byID[m.ID] = m
	}
	for _, id := range chosen {
		m := byID[id]
		items = append(items, administration.Item{MsgID: m.ID, Author: m.Author, Date: m.Date, Text: m.Text})
	}
	var fresh, duplicate int
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		var err error
		fresh, duplicate, err = g.admin.Preview(ctx, tx, items)
		return err
	})
	if err != nil {
		return nil, err
	}
	batch := struct {
		Items  []TgMessage `json:"items"`
		Chosen []int64     `json:"chosen"`
	}{Items: msgs, Chosen: chosen}
	id := uuid.NewString()
	// The progress total counts only the chosen messages, never the whole
	// parsed export: the run reports what is actually committed.
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreImportRaw(ctx, tx, id, g.webHost(ctx), batch, len(chosen))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"batch_id": id, "parsed": len(msgs), "selected": len(chosen),
		"fresh": fresh, "duplicate": duplicate,
		"in_topic": countTopic(msgs), "authors": topAuthors(msgs, 10),
	}, nil
}

func importChosen(msgs []TgMessage, selected []int64) []int64 {
	var out []int64
	for _, m := range msgs {
		if m.InTopic || containsID(selected, m.ID) {
			out = append(out, m.ID)
		}
	}
	return out
}

func containsID(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

func countTopic(msgs []TgMessage) int {
	n := 0
	for _, m := range msgs {
		if m.InTopic {
			n++
		}
	}
	return n
}

func topAuthors(msgs []TgMessage, limit int) []map[string]any {
	counts := map[int64]int{}
	refs := map[int64]string{}
	for _, m := range msgs {
		counts[m.Author]++
		if refs[m.Author] == "" {
			refs[m.Author] = m.AuthorRef
		}
	}
	out := make([]map[string]any, 0, len(counts))
	for id, n := range counts {
		out = append(out, map[string]any{"author": id, "ref": refs[id], "messages": n})
	}
	// Stable enough for a preview table; the UI sorts client-side too.
	return out[:min(len(out), limit)]
}

// ImportState reports the current batch and its progress; a finished or
// failed batch stays visible until the next one replaces it.
func (g *Game) ImportState(ctx context.Context) (any, error) {
	var out struct {
		ID     string `json:"id,omitempty"`
		Status string `json:"status"`
		Total  int    `json:"total"`
		Done   int    `json:"done"`
		Error  string `json:"error,omitempty"`
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		id, _, total, done, status, errMsg, err := g.repo.LatestImportBatch(ctx, tx)
		if err != nil {
			out.Status = "none"
			return nil
		}
		out.ID, out.Total, out.Done, out.Status, out.Error = id, total, done, status, errMsg
		return nil
	})
	return &out, err
}

// ImportStart begins the background commit loop.
func (g *Game) ImportStart(ctx context.Context) error {
	var id string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		var status string
		var e error
		id, _, _, _, status, e = g.repo.PendingImportBatch(ctx, tx)
		if e != nil {
			return errUser("нет подготовленного импорта")
		}
		if status != "prepared" {
			return errUser("импорт уже запущен или завершён")
		}
		return g.repo.SetImportBatchStatus(ctx, tx, id, "running", "")
	})
	if err != nil {
		return err
	}
	g.webHub().Publish("import_progress", map[string]any{"status": "running", "id": id})
	return nil
}

func (g *Game) ImportPause(ctx context.Context) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		id, _, _, _, status, err := g.repo.PendingImportBatch(ctx, tx)
		if err != nil || status != "running" {
			return errUser("нет запущенного импорта")
		}
		if err := g.repo.SetImportBatchStatus(ctx, tx, id, "paused", ""); err != nil {
			return err
		}
		g.webHub().Publish("import_paused", map[string]any{"id": id})
		return nil
	})
}

func (g *Game) ImportResume(ctx context.Context) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		id, _, _, _, status, err := g.repo.PendingImportBatch(ctx, tx)
		if err != nil || status != "paused" {
			return errUser("нет приостановленного импорта")
		}
		return g.repo.SetImportBatchStatus(ctx, tx, id, "running", "")
	})
}

// RunWebImportLoop drains the running batch in portions until it is done,
// paused or failed, and keeps serving later batches for the lifetime of the
// process. It is started by cmd/game when the web UI is enabled and remains
// resumable after restart because the cursor lives in the database.
func (g *Game) RunWebImportLoop(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			g.importStep(ctx)
		}
	}
}

// importStep commits one portion and returns true when the loop may stop.
func (g *Game) importStep(ctx context.Context) bool {
	var id string
	var items []byte
	var total, done int
	var status string
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		var e error
		id, items, total, done, status, e = g.repo.PendingImportBatch(ctx, tx)
		return e
	})
	if err != nil || status != "running" {
		return status == "none"
	}
	var batch struct {
		Items  []TgMessage `json:"items"`
		Chosen []int64     `json:"chosen"`
	}
	if json.Unmarshal(items, &batch) != nil {
		_ = g.transaction(ctx, func(tx pgx.Tx) error {
			return g.repo.SetImportBatchStatus(ctx, tx, id, "failed", "batch_corrupt")
		})
		return true
	}
	portion := batchItems(batch, done, 25)
	if len(portion) == 0 {
		_ = g.transaction(ctx, func(tx pgx.Tx) error {
			return g.repo.AdvanceImportBatch(ctx, tx, id, total, "done")
		})
		g.webHub().Publish("import_done", map[string]any{"id": id, "total": total})
		return true
	}
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		for _, m := range portion {
			// Only the explicit historical tag carried through the batch JSON
			// is written. The current hint (player_tag getchatmember) never
			// substitutes for a historical tag on imported posts.
			if err := g.appendPost(ctx, tx, Post{
				ID: m.ID, User: m.Author, Body: m.Text, Origin: "import",
				Sent: m.Date, SenderTag: m.AuthorTag,
			}); err != nil {
				return err
			}
		}
		return g.repo.AdvanceImportBatch(ctx, tx, id, done+len(portion), "running")
	})
	if err != nil {
		_ = g.transaction(ctx, func(tx pgx.Tx) error {
			return g.repo.SetImportBatchStatus(ctx, tx, id, "failed", strings.TrimSpace(err.Error()))
		})
		g.webHub().Publish("import_error", map[string]string{"error": "импорт остановлен"})
		return true
	}
	g.webHub().Publish("import_progress", map[string]any{"id": id, "done": done + len(portion), "total": total})
	return false
}

// batchItems returns the next portion of chosen messages in date order.
func batchItems(batch struct {
	Items  []TgMessage `json:"items"`
	Chosen []int64     `json:"chosen"`
}, done, portion int) []TgMessage {
	chosen := map[int64]bool{}
	for _, id := range batch.Chosen {
		chosen[id] = true
	}
	var ordered []TgMessage
	for _, m := range batch.Items {
		if chosen[m.ID] {
			ordered = append(ordered, m)
		}
	}
	if done >= len(ordered) {
		return nil
	}
	end := done + portion
	if end > len(ordered) {
		end = len(ordered)
	}
	return ordered[done:end]
}

func (g *Game) webHub() *web.Hub {
	if g.WebHub == nil {
		return web.NewHub()
	}
	return g.WebHub
}
