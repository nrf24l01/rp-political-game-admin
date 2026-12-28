package llmlog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRedactRemovesCredentials(t *testing.T) {
	body := `{"model":"x","api_key":"sk-secret123","messages":[{"role":"system","content":"hi"}]}`
	out := Redact(body)
	if strings.Contains(out, "sk-secret123") {
		t.Fatalf("key leaked: %s", out)
	}
	if !strings.Contains(out, "[redacted]") {
		t.Fatalf("marker missing: %s", out)
	}
	if !strings.Contains(out, `"model":"x"`) {
		t.Fatalf("body corrupted: %s", out)
	}
	header := `POST /v1/chat/completions Authorization: Bearer abc.def.ghi`
	if strings.Contains(Redact(header), "abc.def.ghi") {
		t.Fatalf("authorization leaked: %s", Redact(header))
	}
}

func TestRedactKeepsCleanBody(t *testing.T) {
	body := `{"model":"m","messages":[]}`
	if Redact(body) != body {
		t.Fatalf("clean body changed: %s", Redact(body))
	}
}

func TestParseDropsInvalid(t *testing.T) {
	if _, ok := Parse([]byte(`{"attempt_id":""}`)); ok {
		t.Fatal("empty id accepted")
	}
	if _, ok := Parse([]byte(`{"attempt_id":"a","model":"m","started_at":"2026-01-01T00:00:00Z","status":"weird"}`)); ok {
		t.Fatal("unknown status accepted")
	}
	rec, ok := Parse([]byte(`{"attempt_id":"a","model":"m","stage":"battle","started_at":"2026-01-01T00:00:00Z","status":"ok","request_body":"x","api_key":"k"}`))
	if !ok {
		t.Fatal("valid record rejected")
	}
	if strings.Contains(rec.RequestBody, "k\":") {
		t.Fatalf("redaction skipped: %s", rec.RequestBody)
	}
	if TaskOf("battle") != "battle" || TaskOf("npc_write") != "npc" || TaskOf("tagsuggest") != "sandbox" {
		t.Fatal("task grouping wrong")
	}
	var _ = time.Now
}

func TestLimit(t *testing.T) {
	if len(Limit(strings.Repeat("a", 100), 10)) != 10 {
		t.Fatal("limit not applied")
	}
}

// The split never cuts a Cyrillic rune in half and reassembles exactly,
// including the head and the tail of a multi-megabyte body.
func TestSplitUTF8CyrillicExact(t *testing.T) {
	head := strings.Repeat("Ж", 400*1024)
	tail := "КОНЕЦ-МАРКЕР"
	body := head + tail
	parts := splitUTF8(body, 700<<10)
	var b strings.Builder
	for i, p := range parts {
		if p.part != i+1 {
			t.Fatalf("part numbering wrong: %d", p.part)
		}
		b.WriteString(p.text)
		// Every part is valid UTF-8 (a split rune would panic here).
		if !utf8.ValidString(p.text) {
			t.Fatalf("part %d breaks UTF-8", p.part)
		}
		// Parts stay under the limit.
		if len(p.text) > 700<<10 {
			t.Fatalf("part %d oversized: %d", p.part, len(p.text))
		}
	}
	if b.String() != body {
		t.Fatal("reassembled body differs")
	}
	if !strings.HasSuffix(b.String(), tail) {
		t.Fatal("tail lost")
	}
	// Part count is consistent for JoinChunks.
	for _, p := range parts {
		if p.total != len(parts) {
			t.Fatal("inconsistent totals")
		}
	}
}

// Splitting measures the real encoded size: a body full of quotes and
// HTML-escaping characters widens far past its raw length, yet every part
// must still fit the broker limit and reassemble exactly.
func TestSplitRecordEscapedFitsLimit(t *testing.T) {
	body := strings.Repeat(`"a<b>&c"`, 180*1024) // ~1.4 MB raw, much larger escaped
	rec := Record{
		AttemptID: "b", Model: "m", Stage: "battle", Status: "ok",
		RequestBody: body,
	}
	payloads, err := SplitRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := payloads[0].(Record)
	if !ok {
		t.Fatal("head is not a record")
	}
	var chunks []Chunk
	for _, p := range payloads {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 700<<10 {
			t.Fatalf("encoded payload over the limit: %d", len(raw))
		}
		if c, ok := p.(Chunk); ok {
			chunks = append(chunks, c)
		}
	}
	if meta.RequestParts != len(chunks) || meta.RequestParts < 2 {
		t.Fatalf("expected part count wrong: %d of %d", meta.RequestParts, len(chunks))
	}
	joined, err := JoinChunks(chunks)
	if err != nil {
		t.Fatal(err)
	}
	if joined != body {
		t.Fatal("reassembled body differs")
	}
}

// Redaction must not lose or distort ordinary content: clean text with
// Cyrillic, quotes, and HTML characters passes through unchanged.
func TestRecorderRedactKeepsOrdinaryContent(t *testing.T) {
	r := &Recorder{Secrets: []string{"sk-provider-key-1234"}}
	body := `{"model":"m","messages":[{"role":"user","content":"Привет, \"мир\" <&> — конец"}]}`
	if got := r.redact(body); got != body {
		t.Fatalf("ordinary content distorted:\n got: %s\nwant: %s", got, body)
	}
	echoed := `error: request failed near sk-provider-key-1234 (retry)`
	out := r.redact(echoed)
	if strings.Contains(out, "sk-provider-key-1234") || !strings.Contains(out, "[redacted]") {
		t.Fatalf("bare secret not redacted: %s", out)
	}
}

// JoinChunks rejects a gap inside the range even when the count matches.
func TestJoinChunksGapRejected(t *testing.T) {
	parts := []Chunk{
		{Part: 1, Parts: 3, Text: "а"},
		{Part: 3, Parts: 3, Text: "в"},
	}
	if _, err := JoinChunks(parts); err == nil {
		t.Fatal("gap silently joined")
	}
}

// JoinChunks rejects a missing part and duplicates: silence would mean lost
// text on screen.
func TestJoinChunksValidation(t *testing.T) {
	base := []Chunk{
		{AttemptID: "a", Field: FieldResponse, Part: 1, Parts: 3, Text: "а"},
		{AttemptID: "a", Field: FieldResponse, Part: 2, Parts: 3, Text: "б"},
		{AttemptID: "a", Field: FieldResponse, Part: 3, Parts: 3, Text: "в"},
	}
	if s, err := JoinChunks(base); err != nil || s != "абв" {
		t.Fatalf("complete join failed: %q %v", s, err)
	}
	missing := base[:2]
	if _, err := JoinChunks(missing); err == nil {
		t.Fatal("missing part silently joined")
	}
	dup := append([]Chunk{}, base...)
	dup[1] = base[0]
	if _, err := JoinChunks(dup); err == nil {
		t.Fatal("duplicate part silently joined")
	}
}

// SplitRecord chunks a >1 MB Cyrillic body and every encoded part fits the
// message limit even after JSON escaping.
func TestSplitRecordCyrillicChunksFitLimit(t *testing.T) {
	rec := Record{
		AttemptID: "a", Model: "m", Stage: "battle", Status: "ok",
		RequestBody:  `{"q":"` + strings.Repeat("Ж", 700*1024) + `"}`,
		ResponseBody: `{"content":"` + strings.Repeat("Я", 1100*1024) + `КОНЕЦ"}`,
	}
	payloads, err := SplitRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(payloads) < 2 {
		t.Fatal("oversized record not split")
	}
	var respChunks []Chunk
	for _, p := range payloads {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 700<<10 {
			t.Fatalf("encoded payload over the limit: %d", len(raw))
		}
		if c, ok := p.(Chunk); ok && c.Field == FieldResponse {
			respChunks = append(respChunks, c)
		}
	}
	joined, err := JoinChunks(respChunks)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(joined, "КОНЕЦ") {
		t.Fatal("tail lost across chunks")
	}
}
