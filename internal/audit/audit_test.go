package audit

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestAuditJSONAndNoSecretBody(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)).With("role", "game"))
	defer slog.SetDefault(old)

	PublicPost(101, 2, 7, "player", "101", "1936-06-02", "edit", len("На участке R7 охраны нет."), 5)
	Secret("note-uuid", 1, "created", []string{"DE", "GB"}, 2, "1936-06-02", "1936-09-01", false)
	Job("job-uuid", "battle", "active", "", "attempt-uuid", "input-uuid", 1, 0, 3, 2, 1, 1)
	Stage("battle", "job-uuid", "attempt-uuid", "ok", "", 1234, 100, 50, 0.002, 2)
	Tool("battle", "read_state", "ok", 42)
	Delivery("job-uuid", "dm", "sent", 1, []int64{77})
	Extraction(101, 2, 3, 4, 1)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("want 7 JSON lines, got %d:\n%s", len(lines), buf.String())
	}
	for _, line := range lines {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("not JSON: %s", line)
		}
		if event["role"] != "game" || event["time"] == nil || event["level"] == nil || event["msg"] == nil {
			t.Fatalf("missing envelope: %s", line)
		}
	}
	if !strings.Contains(lines[0], `"msg_id":101`) || !strings.Contains(lines[0], `"body_chars":43`) {
		t.Fatalf("public post must log metadata and length only: %s", lines[0])
	}
	if strings.Contains(lines[0], "На участке R7") || strings.Contains(lines[0], `"body":`) {
		t.Fatalf("public post body appeared in log: %s", lines[0])
	}
	if strings.Contains(lines[1], "body") {
		t.Fatalf("secret body appeared in log: %s", lines[1])
	}
	if strings.Contains(lines[6], "summary") || !strings.Contains(lines[6], `"effects":4`) {
		t.Fatalf("extraction must log counts only: %s", lines[6])
	}
	if !strings.Contains(lines[2], `"job_id":"job-uuid"`) || !strings.Contains(lines[3], `"prompt_tokens":100`) {
		t.Fatalf("missing audit identifiers: %s / %s", lines[2], lines[3])
	}
}
