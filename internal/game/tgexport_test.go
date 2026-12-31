package game

import (
	"testing"
	"time"
)

// exportSample is a synthetic export: chat id 2507123456, «События» topic
// root 700, a rival topic root 800. Chains, a foreign-chat reply, a cycle,
// a media-only post and a service entry cover the parsing rules.
const exportSample = `{
  "id": "2507123456",
  "name": "Игра 1936",
  "messages": [
    {"id": 10, "type": "service", "date": "2024-01-01T10:00:00", "from": "Аня", "from_id": "user111", "action": "joined"},
    {"id": 11, "type": "message", "date_unixtime": "1704103260", "date": "2024-01-01T10:01:00", "from": "Аня", "from_id": "user111",
     "sender_tag": "@исторический_тег", "reply_to_message_id": 700, "text": "Германия объявляет мобилизацию"},
    {"id": 12, "type": "message", "date": "2024-01-01T10:02:00", "from": "Борис", "from_id": "user222",
     "text": [{"type": "link", "text": "https://example.com"}, {"type": "plain", "text": " просто текст"}, " Франция отвечает"]},
    {"id": 13, "type": "message", "date": "2024-01-01T10:03:00", "from": "Вера", "from_id": "user333",
     "reply_to_message_id": 11, "text": "Ответ в той же теме"},
    {"id": 14, "type": "message", "date": "2024-01-01T10:04:00", "from": "Аня", "from_id": "user111",
     "text": "https://t.me/c/2507123456/19"},
    {"id": 15, "type": "message", "date": "2024-01-01T10:05:00", "from": "Вера", "from_id": "user333",
     "reply_to_message_id": 13, "text": "Ответ на ответ, корень через два шага"},
    {"id": 16, "type": "message", "date": "2024-01-01T10:06:00", "from": "Борис", "from_id": "user222",
     "reply_to_message_id": 11, "reply_to_peer_id": "channel999000111", "text": "Ответ в чужой чат"},
    {"id": 17, "type": "message", "date": "2024-01-01T10:07:00", "from": "Аня", "from_id": "user111",
     "reply_to_message_id": 800, "text": "Сообщение в соседней ветке"},
    {"id": 18, "type": "message", "date": "2024-01-01T10:08:00", "from": "Борис", "from_id": "user222",
     "reply_to_message_id": 16, "text": "Ответ на сообщение с чужим peer"},
    {"id": 19, "type": "message", "date": "2024-01-01T10:09:00", "from": "Вера", "from_id": "user333",
     "photo": {"width": 100}, "text": ""},
    {"id": 20, "type": "message", "date": "2024-01-01T10:10:00", "from": "Аня", "from_id": "user111",
     "reply_to_message_id": 21, "text": "Цикл один"},
    {"id": 21, "type": "message", "date": "2024-01-01T10:11:00", "from": "Борис", "from_id": "user222",
     "reply_to_message_id": 20, "text": "Цикл два"}
  ]
}`

func TestParseTelegramExportSkipsServiceAndJoinsEntities(t *testing.T) {
	const eventsThread = 700
	msgs, err := ParseTelegramExport([]byte(exportSample), eventsThread, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Service entry 10 and the media-only post 19 are dropped; everything
	// else parses. The cycle 20<->21 is walked safely.
	if len(msgs) != 10 {
		t.Fatalf("expected 10 messages after skipping service and empty media, got %d", len(msgs))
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
	// Message 11 replies to the root directly; 13 and 15 reach it through a
	// reliable in-chat chain; 17 belongs to another topic; 18 stops at a
	// foreign-peer parent; the cycle members never reach the root.
	inTopic := map[int64]bool{}
	for _, m := range msgs {
		inTopic[m.ID] = m.InTopic
	}
	if !inTopic[11] || !inTopic[13] || !inTopic[15] {
		t.Fatalf("topic chain detection wrong: %+v", msgs)
	}
	for _, id := range []int64{12, 14, 16, 17, 18, 20, 21} {
		if inTopic[id] {
			t.Fatalf("message %d must not be in topic: %+v", id, inTopic)
		}
	}
	// date_unixtime wins over the ISO string.
	if msgs[0].Date != time.Unix(1704103260, 0).UTC() {
		t.Fatalf("date parse wrong: %s", msgs[0].Date)
	}
	// A reply with a foreign reply_to_peer_id never counts as an in-chat
	// reply, and a child of such a message has no usable chain either.
	for _, m := range msgs {
		if m.ID == 16 && (m.ReplyTo != 0 || m.Reply) {
			t.Fatalf("foreign peer reply kept: %+v", m)
		}
		if m.ID == 18 && m.ReplyTo != 16 {
			t.Fatalf("child of foreign-peer message lost its link: %+v", m)
		}
	}
}

func TestParseTelegramExportBoundaries(t *testing.T) {
	msgs, err := ParseTelegramExport([]byte(exportSample), 700, 0, 12, 13)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].ID != 12 || msgs[1].ID != 13 {
		t.Fatalf("inclusive range wrong: %+v", msgs)
	}
	// Message 13 is in the topic even though its parent 11 lies outside the
	// selected range: chains resolve through out-of-range parents.
	if !msgs[1].InTopic {
		t.Fatalf("out-of-range parent chain lost: %+v", msgs)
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

// An export without a parseable chat id still keeps plain in-chat replies:
// the Desktop export omits reply_to_peer_id for ordinary answers.
func TestParseTelegramExportWithoutChatID(t *testing.T) {
	const raw = `{"messages": [
		{"id": 5, "type": "message", "date": "2024-01-01T10:00:00", "from": "Аня", "from_id": "user111", "text": "Корень"},
		{"id": 6, "type": "message", "date": "2024-01-01T10:01:00", "from": "Борис", "from_id": "user222",
		 "reply_to_message_id": 5, "text": "Прямой ответ"}
	]}`
	msgs, err := ParseTelegramExport([]byte(raw), 5, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected both messages, got %d", len(msgs))
	}
	// The plain in-chat reply is kept even though the export carries no
	// parseable chat id; it also resolves to the topic root. The root itself
	// has no reply link, so it stays outside the reliable set unless it
	// self-replies like a real Telegram topic header.
	if msgs[1].ReplyTo != 5 || !msgs[1].InTopic || msgs[0].InTopic {
		t.Fatalf("root chain lost without chat id: %+v", msgs)
	}
}

// A long reply chain (no cycles) resolves in linear time thanks to memoised
// roots; the result stays correct for every member of the thread.
func TestTgChainRootLongChain(t *testing.T) {
	const n = 20000
	replies := make(map[int64]int64, n+1)
	for i := int64(1); i <= n; i++ {
		replies[i] = i - 1
	}
	const root = int64(0)
	// With root 0 unreachable, the chain resolves to its topmost ancestor.
	if got := tgChainRoot(replies, n, root); got != 1 {
		t.Fatalf("long chain root: %d", got)
	}
	// Cycle: never resolves, terminates.
	replies[n+1] = n + 2
	replies[n+2] = n + 1
	if got := tgChainRoot(replies, n+1, root); got != 0 {
		t.Fatalf("cycle resolved: %d", got)
	}
}

// TestParseImportTopicLink proves the topic anchor parsing: a t.me link to
// any message of a topic carries the topic id in the first numeric segment
// after the chat, and a bare number is the topic id itself.
func TestParseImportTopicLink(t *testing.T) {
	cases := []struct {
		in          string
		topic       int64
		expectError bool
	}{
		{"https://t.me/c/2507123456/20/456", 20, false},
		{"t.me/mygame/20/456?single", 20, false},
		{"20", 20, false},
		{"https://t.me/c/2507123456/456", 0, true}, // no topic segment
		{"https://t.me/mygame/456", 0, true},       // plain message link
		{"", 0, true},
		{"oops", 0, true},
	}
	for _, c := range cases {
		topic, err := ParseImportTopicLink(c.in)
		if c.expectError != (err != nil) {
			t.Fatalf("%q: err=%v", c.in, err)
		}
		if err == nil && topic != c.topic {
			t.Fatalf("%q: topic=%d want %d", c.in, topic, c.topic)
		}
	}
}

// TestParseTelegramExportAnchorTopic proves the import source topic can be
// set by a link to any of its messages: the topic root may be absent from
// the export entirely — chains stop at the missing root id, which still
// equals the topic id from the link, so every member is detected. An
// explicit anchor replaces the registered «События» topic.
func TestParseTelegramExportAnchorTopic(t *testing.T) {
	// The topic root 900 is NOT part of the export; only its messages are.
	const raw = `{
  "id": "2507123456",
  "messages": [
    {"id": 30, "type": "message", "date": "2024-01-01T10:00:00", "from": "Аня", "from_id": "user111",
     "reply_to_message_id": 900, "text": "Верх темы без корня"},
    {"id": 31, "type": "message", "date": "2024-01-01T10:01:00", "from": "Борис", "from_id": "user222",
     "reply_to_message_id": 30, "text": "Ответ через шаг"},
    {"id": 32, "type": "message", "date": "2024-01-01T10:02:00", "from": "Вера", "from_id": "user333",
     "text": "Совсем вне тем"}
  ]
}`
	msgs, err := ParseTelegramExport([]byte(raw), 700, 900, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	inTopic := map[int64]bool{}
	for _, m := range msgs {
		inTopic[m.ID] = m.InTopic
	}
	if !inTopic[30] || !inTopic[31] || inTopic[32] {
		t.Fatalf("anchor topic detection wrong: %+v", inTopic)
	}
}
