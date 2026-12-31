// Parsing of Telegram Desktop chat exports (result.json). The parser extracts
// public event messages, resolves author ids, skips service messages and
// separates messages that are reliably inside the registered «События» topic
// from everything else, which needs manual selection in the UI.
package game

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TgMessage is one parsed export entry.
type TgMessage struct {
	ID        int64     `json:"id"`
	Author    int64     `json:"author"`
	AuthorTag string    `json:"author_tag"`
	AuthorRef string    `json:"author_ref"`
	Date      time.Time `json:"date"`
	Text      string    `json:"text"`
	ReplyTo   int64     `json:"reply_to"`
	InTopic   bool      `json:"in_topic"`
	Reply     bool      `json:"reply"` // an answer recognised by reply_to or a quoted link
}

// ParseTelegramExport reads a Telegram Desktop result.json. eventsThread is
// the registered «События» topic id; anchorTopic, when non-zero, replaces it
// with the topic named by a link to any of its messages (the topic root may
// be absent from the export entirely). A message counts as reliably inside
// the topic when a chain of in-chat reply_to_message_id links reaches the
// topic root, including through parents that lie outside the selected range
// or are missing from the export: a chain stops at the topmost referenced
// ancestor, and that id is exactly the root named by the anchor link. The
// Desktop export carries no message_thread_id, so anything else stays
// unsorted and requires manual selection. fromID..toID bound the range
// inclusive (toID==0 means «to the end»). Replies that point into another
// chat (reply_to_peer_id of a foreign id) never count, service messages and
// media-only posts never become events.
func ParseTelegramExport(raw []byte, eventsThread, anchorTopic, fromID, toID int64) ([]TgMessage, error) {
	var doc struct {
		ID       json.Number `json:"id"`
		Messages []struct {
			ID               int64           `json:"id"`
			Type             string          `json:"type"`
			Date             string          `json:"date"`
			DateUnixtime     string          `json:"date_unixtime"`
			From             string          `json:"from"`
			FromID           string          `json:"from_id"`
			Actor            string          `json:"actor"`
			ActorID          string          `json:"actor_id"`
			SenderTag        string          `json:"sender_tag"`
			Text             json.RawMessage `json:"text"`
			ReplyToMessageID int64           `json:"reply_to_message_id"`
			ReplyToPeerID    string          `json:"reply_to_peer_id"`
			Photo            json.RawMessage `json:"photo"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: result.json", errImportInvalid)
	}
	chatID, _ := doc.ID.Int64()
	if chatID == 0 {
		chatID, _ = parseTgID(doc.ID.String())
	}
	// Index of every export entry (including service and out-of-range ones):
	// message id -> the in-chat message it replies to. Only links inside the
	// exported chat are followed; foreign peer ids are dropped here so a
	// chain never crosses into another topic owner's chat.
	replies := make(map[int64]int64, len(doc.Messages))
	for _, m := range doc.Messages {
		replies[m.ID] = tgReplyTarget(chatID, m.ReplyToMessageID, m.ReplyToPeerID)
	}
	out := make([]TgMessage, 0, len(doc.Messages))
	for _, m := range doc.Messages {
		// Service messages (joined, migrated, pinned) and media-only posts
		// without text never become events.
		if m.Type != "message" || len(m.Text) == 0 {
			continue
		}
		if m.ID < fromID || (toID > 0 && m.ID > toID) {
			continue
		}
		author, ref := tgAuthor(m.FromID, m.From, m.ActorID, m.Actor)
		text, err := tgText(m.Text)
		if err != nil || text == "" {
			continue
		}
		replyTo := replies[m.ID]
		date := tgDate(m.DateUnixtime, m.Date)
		// A reliable topic signal is a reply chain of any depth that reaches
		// the topic root; cycles and missing parents end the walk safely. An
		// explicit anchor link names the source topic and replaces the
		// registered one.
		root := eventsThread
		if anchorTopic != 0 {
			root = anchorTopic
		}
		inTopic := root != 0 && tgChainRoot(replies, replyTo, root) == root
		out = append(out, TgMessage{
			ID: m.ID, Author: author, AuthorRef: ref,
			// The historical tag is only an explicit sender_tag field of the
			// export. Display names and current usernames of from/actor are
			// never tags; without the field the tag stays empty.
			AuthorTag: m.SenderTag,
			Date:      date, Text: text, ReplyTo: replyTo, InTopic: inTopic,
			Reply: replyTo != 0 || strings.Contains(text, "t.me/"),
		})
	}
	return out, nil
}

// tgReplyTarget keeps a reply link only when it points inside the exported
// chat. A reply without reply_to_peer_id is always in-chat: the Desktop
// export omits the peer for ordinary replies. An unknown/foreign peer id
// makes the link unusable for topic detection and returns 0; when the export
// carries no parseable chat id a peer id cannot be verified and the link is
// dropped as a safety measure (direct replies without a peer stay intact).
func tgReplyTarget(chatID, replyTo int64, peerID string) int64 {
	if replyTo == 0 {
		return 0
	}
	if peerID == "" {
		return replyTo
	}
	if chatID == 0 {
		return 0
	}
	peer, err := parseTgID(peerID)
	if err != nil || peer != chatID {
		return 0
	}
	return replyTo
}

// tgChainRoot walks reply parents up to the root and returns the root id (or
// 0). Every resolution, including failures, is memoised with path compression
// so a long thread or a wide cycle costs linear work overall. A chain ends at
// its topmost referenced ancestor — the id that exists as a reply target even
// when the message itself is absent from the export — and that id is the
// chain root: this is how a topic whose root message is missing from the
// export is still resolved. Only cycles (and a zero start) return 0.
func tgChainRoot(replies map[int64]int64, from, root int64) int64 {
	// resolved[id] = root reachable from id, or -1 when the chain loops.
	resolved := make(map[int64]int64)
	var walk func(int64, map[int64]bool) int64
	walk = func(cur int64, path map[int64]bool) int64 {
		if cur == 0 {
			return -1
		}
		if r, ok := resolved[cur]; ok {
			return r
		}
		if cur == root {
			resolved[cur] = root
			return root
		}
		if parent := replies[cur]; parent == 0 {
			// Topmost ancestor: present leaf or a parent missing from the
			// export. Either way this id is the chain root.
			resolved[cur] = cur
			return cur
		}
		if path[cur] {
			// Cycle: the reply graph is static, so this outcome is stable.
			resolved[cur] = -1
			return -1
		}
		path[cur] = true
		r := walk(replies[cur], path)
		delete(path, cur)
		resolved[cur] = r
		return r
	}
	if r := walk(from, map[int64]bool{}); r >= 0 {
		return r
	}
	return 0
}

// tgDate prefers date_unixtime, which the export always carries, and falls
// back to the ISO date string for hand-written fixtures.
func tgDate(unix, iso string) time.Time {
	if u, err := strconv.ParseInt(unix, 10, 64); err == nil && u > 0 {
		return time.Unix(u, 0).UTC()
	}
	if t, err := time.Parse("2006-01-02T15:04:05", iso); err == nil {
		return t
	}
	return time.Time{}
}

func tgAuthor(fromID, from, actorID, actor string) (int64, string) {
	id, _ := parseTgID(fromID)
	if id == 0 {
		id, _ = parseTgID(actorID)
	}
	name := from
	if name == "" {
		name = actor
	}
	return id, name
}

func parseTgID(s string) (int64, error) {
	s = strings.TrimPrefix(s, "user")
	s = strings.TrimPrefix(s, "channel")
	if s == "" {
		return 0, fmt.Errorf("%w: author id", errImportInvalid)
	}
	return strconv.ParseInt(s, 10, 64)
}

// tgText joins the export text: a plain string or an array of strings and
// entities ({"type":"link","text":...}).
func tgText(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), nil
	}
	var parts []any
	if json.Unmarshal(raw, &parts) != nil {
		return "", fmt.Errorf("%w: text", errImportInvalid)
	}
	var b strings.Builder
	for _, p := range parts {
		switch v := p.(type) {
		case string:
			b.WriteString(v)
		case map[string]any:
			if t, ok := v["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return strings.TrimSpace(b.String()), nil
}

// ParseImportTopicLink extracts the topic id from a t.me link to any message
// of that topic (t.me/c/<chat>/<topic>/<msg> or t.me/<group>/<topic>/<msg>)
// and accepts a bare topic id as well. A single-segment message link carries
// no topic and is refused: the source topic cannot be derived from it.
func ParseImportTopicLink(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("%w: пустая ссылка", errImportInvalid)
	}
	if i := strings.LastIndex(s, "t.me/"); i >= 0 {
		segs := strings.Split(s[i:], "/")
		rest := segs[1:]
		// A private-chat link carries the marker segment «c» before the
		// chat id; both are skipped, the topic id follows them.
		if len(rest) > 0 && rest[0] == "c" {
			rest = rest[2:]
		} else {
			rest = rest[1:]
		}
		if len(rest) < 2 {
			return 0, fmt.Errorf("%w: в ссылке нет номера топика: нужен адрес вида t.me/<группа>/<топик>/<сообщение>", errImportInvalid)
		}
		topic, err := strconv.ParseInt(strings.TrimSuffix(rest[0], "?single"), 10, 64)
		if err != nil || topic <= 0 {
			return 0, fmt.Errorf("%w: в ссылке нет номера топика: нужен адрес вида t.me/<группа>/<топик>/<сообщение>", errImportInvalid)
		}
		return topic, nil
	}
	topic, err := strconv.ParseInt(s, 10, 64)
	if err != nil || topic <= 0 {
		return 0, fmt.Errorf("%w: ссылка топика", errImportInvalid)
	}
	return topic, nil
}

// ParseImportBoundaries accepts «123», «123-456» or a t.me link and returns
// an inclusive [from,to) range; to==0 means «to the end».
func ParseImportBoundaries(s string) (int64, int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, nil
	}
	if i := strings.LastIndex(s, "t.me/"); i >= 0 {
		// https://t.me/c/<chat>/<id> — the last numeric path element.
		tail := s[i:]
		segs := strings.Split(tail, "/")
		last := segs[len(segs)-1]
		if id, err := strconv.ParseInt(strings.TrimSuffix(last, "?single"), 10, 64); err == nil {
			return id, id, nil
		}
		return 0, 0, fmt.Errorf("%w: t.me link", errImportInvalid)
	}
	if from, to, ok := strings.Cut(s, "-"); ok {
		a, err := strconv.ParseInt(strings.TrimSpace(from), 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: from", errImportInvalid)
		}
		b, err := strconv.ParseInt(strings.TrimSpace(to), 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: to", errImportInvalid)
		}
		if b < a {
			return 0, 0, fmt.Errorf("%w: range order", errImportInvalid)
		}
		return a, b, nil
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: id", errImportInvalid)
	}
	return id, id, nil
}
