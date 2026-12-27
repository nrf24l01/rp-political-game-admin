package game

import (
	"testing"
	"time"
)

const exportSample = `{
  "name": "Игра 1936",
  "messages": [
    {"id": 10, "type": "service", "date": "2024-01-01T10:00:00", "from": "Аня", "from_id": "user111", "action": "joined"},
    {"id": 11, "type": "message", "date": "2024-01-01T10:01:00", "from": "Аня", "from_id": "user111",
     "sender_tag": "@исторический_тег", "reply_to_message_id": 700, "text": "Германия объявляет мобилизацию"},
    {"id": 12, "type": "message", "date": "2024-01-01T10:02:00", "from": "Борис", "from_id": "user222",
     "text": [{"type": "link", "text": "https://example.com"}, {"type": "plain", "text": " просто текст"}, " Франция отвечает"]},
    {"id": 13, "type": "message", "date": "2024-01-01T10:03:00", "from": "Вера", "from_id": "user333",
     "reply_to_message_id": 11, "text": "Ответ в другой теме"},
    {"id": 14, "type": "message", "date": "2024-01-01T10:04:00", "from": "Аня", "from_id": "user111",
     "text": "https://t.me/c/2507123456/19"}
  ]
}`

func TestParseTelegramExportSkipsServiceAndJoinsEntities(t *testing.T) {
	const eventsThread = 700
	msgs, err := ParseTelegramExport([]byte(exportSample), eventsThread, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages after skipping the service entry, got %d", len(msgs))
	}
	if msgs[0].ID != 11 || msgs[0].Author != 111 || msgs[0].Text != "Германия объявляет мобилизацию" {
		t.Fatalf("first message wrong: %+v", msgs[0])
	}
	if msgs[1].Text != "https://example.com просто текст Франция отвечает" {
		t.Fatalf("entity join wrong: %q", msgs[1].Text)
	}
	// Only the explicit sender_tag field is a historical tag; the display
	// name of from/actor never becomes one (message 12 has no sender_tag).
	if msgs[0].AuthorTag != "@исторический_тег" || msgs[1].AuthorTag != "" {
		t.Fatalf("tag mapping wrong: %+v", msgs)
	}
	// Only a reply to the topic root counts as reliably inside «События».
	if !msgs[0].InTopic || msgs[2].InTopic {
		t.Fatalf("topic detection wrong: %+v", msgs)
	}
	if msgs[0].Date != time.Date(2024, 1, 1, 10, 1, 0, 0, time.UTC) {
		t.Fatalf("date parse wrong: %s", msgs[0].Date)
	}
}

func TestParseTelegramExportBoundaries(t *testing.T) {
	msgs, err := ParseTelegramExport([]byte(exportSample), 700, 12, 13)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].ID != 12 || msgs[1].ID != 13 {
		t.Fatalf("inclusive range wrong: %+v", msgs)
	}
}

func TestParseImportBoundaries(t *testing.T) {
	cases := []struct {
		in          string
		from, to    int64
		expectError bool
	}{
		{"", 0, 0, false},
		{"12", 12, 12, false},
		{"12-40", 12, 40, false},
		{"https://t.me/c/2507123456/19", 19, 19, false},
		{"oops", 0, 0, true},
		{"40-12", 0, 0, true},
	}
	for _, c := range cases {
		from, to, err := ParseImportBoundaries(c.in)
		if c.expectError != (err != nil) {
			t.Fatalf("%q: err=%v", c.in, err)
		}
		if err == nil && (from != c.from || to != c.to) {
			t.Fatalf("%q: got %d..%d", c.in, from, to)
		}
	}
}
