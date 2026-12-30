// LLM call journal: one record per actual provider HTTP attempt. The engine
// records in its shared transport and forwards over the closed NATS subject
// ai.v1.llmlog; game stores with idempotent insert. Authorization headers and
// provider keys are redacted before anything leaves the engine process.
package llmlog

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Record is one provider HTTP attempt.
type Record struct {
	AttemptID    string     `json:"attempt_id"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Model        string     `json:"model"`
	Stage        string     `json:"stage"`
	Task         string     `json:"task"`
	Status       string     `json:"status"` // ok, error, timeout, incomplete
	HTTPStatus   int        `json:"http_status,omitempty"`
	RequestBody  string     `json:"request_body"`
	ResponseBody string     `json:"response_body,omitempty"`
	Error        string     `json:"error,omitempty"`
	TokensIn     int        `json:"tokens_in,omitempty"`
	TokensOut    int        `json:"tokens_out,omitempty"`
	CostUSD      *float64   `json:"cost_usd,omitempty"`
	DurationMS   int        `json:"duration_ms"`
	// Agent-timeline linkage. TraceID groups one task (the job id from the
	// scope, or a fresh UUID when a run carries no scope). ParentAttemptID
	// pins a tool call to the HTTP attempt whose response contained it.
	TraceID         string `json:"trace_id,omitempty"`
	ToolCallID      string `json:"tool_call_id,omitempty"`
	ToolName        string `json:"tool_name,omitempty"`
	ParentAttemptID string `json:"parent_attempt_id,omitempty"`
	// Expected part counts for oversized bodies, carried by the metadata
	// head. Zero means the body travels whole inside the record (or the
	// body is empty); the consumer stores both counts so a lost part is
	// detectable even when the rest arrived.
	RequestParts  int `json:"request_parts,omitempty"`
	ResponseParts int `json:"response_parts,omitempty"`
}

// NewID returns a fresh attempt id.
func NewID() string { return uuid.NewString() }

// secretsRedact lists substrings that must never survive into the journal.
var secretsRedact = []string{"authorization", "api_key", "apikey", "bearer ", "x-api-key"}

// Redact removes credential material from a body. Values of sensitive JSON
// keys are replaced with "[redacted]"; the scan is case-insensitive and
// single-pass, so a large body stays linear.
func Redact(body string) string {
	lower := strings.ToLower(body)
	var b strings.Builder
	b.Grow(len(body))
	i := 0
	for i < len(body) {
		found := -1
		keyLen := 0
		for _, key := range secretsRedact {
			if j := strings.Index(lower[i:], key); j >= 0 {
				if found < 0 || i+j < found {
					found, keyLen = i+j, len(key)
				}
			}
		}
		if found < 0 {
			b.WriteString(body[i:])
			break
		}
		b.WriteString(body[i:found])
		// Skip the key itself and separators to the value start.
		j := found + keyLen
		for j < len(body) && (body[j] == '"' || body[j] == ':' || body[j] == ' ' || body[j] == '\'') {
			j++
		}
		// Determine the value span: quoted or until a delimiter.
		var end int
		if j < len(body) && (body[j] == '"' || body[j] == '\'') {
			q := body[j]
			end = strings.IndexRune(body[j+1:], rune(q))
			end = j + 1 + max(end, 0)
			if end < len(body) {
				end++
			}
		} else {
			end = j
			for end < len(body) && body[end] != ',' && body[end] != '}' && body[end] != '"' && body[end] != '\n' {
				end++
			}
		}
		b.WriteString(strings.ToLower(body[found : found+keyLen]))
		b.WriteString(": \"[redacted]\"")
		// Drop the sensitive value, keep the rest for scanning.
		if end <= found {
			i = found + keyLen
		} else {
			i = end
		}
	}
	return b.String()
}

// Limit truncates a body to a bounded size for storage.
func Limit(body string, maxBytes int) string {
	if len(body) <= maxBytes {
		return body
	}
	return body[:maxBytes]
}

// Decode extracts a compact view for the list: model, stage, message count.
// It never logs; the web layer decides what to show.
func StageOf(record Record) string {
	if record.Stage != "" {
		return record.Stage
	}
	return "unknown"
}

// Task groups stages: extraction, npc, battle, answer, review, sandbox.
func TaskOf(stage string) string {
	switch {
	case strings.HasPrefix(stage, "npc"):
		return "npc"
	case strings.Contains(stage, "review"):
		return "review"
	case stage == "battle":
		return "battle"
	case stage == "extract":
		return "extract"
	case stage == "answer":
		return "answer"
	case stage == "tagsuggest" || stage == "sandbox":
		return "sandbox"
	}
	return "other"
}

// Parse validates a wire record: unknown or tampered payloads are dropped.
func Parse(raw []byte) (Record, bool) {
	var r Record
	if json.Unmarshal(raw, &r) != nil {
		return r, false
	}
	if r.AttemptID == "" || r.Model == "" || r.StartedAt.IsZero() {
		return r, false
	}
	switch r.Status {
	case "ok", "error", "timeout", "incomplete":
	default:
		return r, false
	}
	r.Error = Limit(r.Error, 4096)
	return r, true
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// chunkLimit keeps one NATS message under the broker payload limit
// (bus.MaxPayload is 900 KB; the headroom covers the JSON envelope and the
// worst-case escaping of UTF-8, which json.Marshal never widens but which
// we still measure on the encoded payload before publishing).
const chunkLimit = 700 << 10

// Field names of the splitable body columns.
const (
	FieldRequest  = "request_body"
	FieldResponse = "response_body"
)

// Chunk is one part of an oversized body. The metadata record always goes
// first with empty bodies; the consumer assembles the parts on read.
type Chunk struct {
	AttemptID string `json:"attempt_id"`
	Field     string `json:"field"`
	Part      int    `json:"part"`
	Parts     int    `json:"parts"`
	Text      string `json:"text"`
}

// IsChunk reports whether a wire message carries a body part.
func IsChunk(raw []byte) bool {
	var probe struct {
		Field string `json:"field"`
	}
	return json.Unmarshal(raw, &probe) == nil && probe.Field != ""
}

// SplitRecord produces the wire payloads for one record: the metadata record
// first, then the body chunks when a body exceeds the message limit. Bodies
// fit inside the limit travel whole inside the record. The split respects
// UTF-8 rune boundaries: Cyrillic stays intact across parts, and every part
// is measured by its encoded JSON length, so escaping can never push a
// message over the broker limit.
func SplitRecord(r Record) ([]any, error) {
	// The encoded head must fit too; shrink the body budget if the metadata
	// alone is large.
	head, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var out []any
	if len(head) <= chunkLimit {
		return []any{r}, nil
	}
	// Oversized: strip the bodies from the head record and split them.
	meta := r
	meta.RequestBody, meta.ResponseBody = "", ""
	out = []any{}
	var reqParts, respParts int
	for _, field := range []string{FieldRequest, FieldResponse} {
		text := r.RequestBody
		if field == FieldResponse {
			text = r.ResponseBody
		}
		if text == "" {
			continue
		}
		chunks := splitUTF8(text, chunkBudget(r.AttemptID, field))
		for _, chunk := range chunks {
			payload := Chunk{
				AttemptID: r.AttemptID, Field: field,
				Part: chunk.part, Parts: chunk.total, Text: chunk.text,
			}
			// Escaping check: the encoded part must fit. The content is
			// measured, not assumed.
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			if len(encoded) > chunkLimit {
				return nil, fmt.Errorf("llmlog: chunk %d of %s exceeds the message limit: %d",
					chunk.part, field, len(encoded))
			}
			out = append(out, payload)
		}
		if field == FieldRequest {
			reqParts = len(chunks)
		} else {
			respParts = len(chunks)
		}
	}
	// The head carries the expected part counts so a lost part is a
	// corruption, not silently truncated text. Counts are set (including
	// zero for a whole-traveling body) before the head is appended.
	meta.RequestParts, meta.ResponseParts = reqParts, respParts
	metaHead, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if len(metaHead) > chunkLimit {
		return nil, fmt.Errorf("llmlog: metadata exceeds the message limit: %d", len(metaHead))
	}
	out = append([]any{meta}, out...)
	return out, nil
}

type chunkSpan struct {
	part, total int
	text        string
}

// chunkBudget is the byte budget for a chunk's encoded text: the message
// limit minus the worst-case envelope (wide part counters), so the escaped
// content alone is measured against the remaining room.
func chunkBudget(attemptID, field string) int {
	env, err := json.Marshal(Chunk{AttemptID: attemptID, Field: field, Part: 9999, Parts: 9999})
	if err != nil {
		return chunkLimit / 2
	}
	budget := chunkLimit - len(env)
	if budget < 64 {
		budget = 64
	}
	return budget
}

// splitUTF8 cuts text into parts whose JSON-encoded length stays within the
// byte budget, measured on the actually encoded string: escaping of quotes
// and of <, >, & widens the payload well beyond the raw byte count, so the
// raw size is not a safe bound. Cuts never split a UTF-8 rune, so Cyrillic
// and other multi-byte scripts reassemble exactly.
func splitUTF8(text string, budget int) []chunkSpan {
	var out []chunkSpan
	for start := 0; start < len(text); {
		if encodedLen(text[start:]) <= budget {
			out = append(out, chunkSpan{part: len(out) + 1, text: text[start:]})
			break
		}
		// Binary search for the largest rune-boundary cut whose encoding
		// fits: encoded length grows monotonically with the prefix.
		lo, hi := 1, len(text)-start
		end := start + 1
		for lo <= hi {
			mid := start + (lo+hi)/2
			if encodedLen(text[start:mid]) <= budget {
				end = mid
				lo = mid - start + 1
			} else {
				hi = mid - start - 1
			}
		}
		for end > start && !utf8.RuneStart(text[end]) {
			end--
		}
		if end <= start { // degenerate tiny budget: advance one rune
			_, size := utf8.DecodeRuneInString(text[start:])
			end = start + size
		}
		out = append(out, chunkSpan{part: len(out) + 1, text: text[start:end]})
		start = end
	}
	// Fill in totals now that the count is known.
	for i := range out {
		out[i].total = len(out)
	}
	return out
}

// encodedLen is the JSON-encoded byte length of a string, quotes included.
func encodedLen(s string) int {
	b, err := json.Marshal(s)
	if err != nil {
		return len(s) + 2
	}
	return len(b)
}

// JoinChunks assembles a body from its ordered parts and validates the
// count: a missing part is a corruption, not silently lost text.
func JoinChunks(parts []Chunk) (string, error) {
	if len(parts) == 0 {
		return "", nil
	}
	total := parts[0].Parts
	for _, p := range parts {
		if p.Parts != total {
			return "", fmt.Errorf("llmlog: inconsistent part counts: %d vs %d", p.Parts, total)
		}
	}
	seen := map[int]bool{}
	for _, p := range parts {
		if seen[p.Part] {
			return "", fmt.Errorf("llmlog: duplicate part %d", p.Part)
		}
		seen[p.Part] = true
	}
	if len(parts) != total {
		return "", fmt.Errorf("llmlog: incomplete body: %d of %d parts", len(parts), total)
	}
	sorted := append([]Chunk{}, parts...)
	for i := range sorted {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j].Part < sorted[i].Part {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}
	// The parts must be exactly 1..total: any gap is lost text.
	for i, p := range sorted {
		if p.Part != i+1 {
			return "", fmt.Errorf("llmlog: incomplete body: expected part %d, got %d of %d",
				i+1, p.Part, total)
		}
	}
	var b strings.Builder
	for _, p := range sorted {
		b.WriteString(p.Text)
	}
	return b.String(), nil
}
