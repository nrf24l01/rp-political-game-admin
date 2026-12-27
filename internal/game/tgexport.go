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
// the registered «События» topic id. A message counts as reliably inside the
// topic only when its reply_to_message_id points at the topic root; the
// Desktop export carries no message_thread_id, so anything else stays
// unsorted and requires manual selection. fromID..toID bound the range
// inclusive (toID==0 means «to the end»).
func ParseTelegramExport(raw []byte, eventsThread, fromID, toID int64) ([]TgMessage, error) {
	var doc struct {
		Name     string `json:"name"`
		Messages []struct {
			ID               int64           `json:"id"`
			Type             string          `json:"type"`
			Date             string          `json:"date"`
			From             string          `json:"from"`
			FromID           string          `json:"from_id"`
			Actor            string          `json:"actor"`
			ActorID          string          `json:"actor_id"`
			SenderTag        string          `json:"sender_tag"`
			Text             json.RawMessage `json:"text"`
			ReplyToMessageID int64           `json:"reply_to_message_id"`
			SavedFrom        string          `json:"saved_from"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: result.json", errImportInvalid)
	}
	out := make([]TgMessage, 0, len(doc.Messages))
	for _, m := range doc.Messages {
		// Service messages (joined, migrated, pinned) never become events.
		if m.Type != "message" || len(m.Text) == 0 {
			continue
		}
		if m.ID < fromID || (toID > 0 && m.ID > toID) {
			continue
		}
		author, ref := tgAuthor(m.FromID, m.From, m.ActorID, m.Actor)
		text, err := tgText(m.Text)
		if err != nil {
			continue
		}
		date, derr := time.Parse("2006-01-02T15:04:05", m.Date)
		if derr != nil {
			date = time.Time{}
		}
		// Only a direct reply to the topic root is a reliable topic signal.
		inTopic := eventsThread != 0 && m.ReplyToMessageID == eventsThread
		out = append(out, TgMessage{
			ID: m.ID, Author: author, AuthorRef: ref,
			// The historical tag is only an explicit sender_tag field of the
			// export. Display names and current usernames of from/actor are
			// never tags; without the field the tag stays empty.
			AuthorTag: m.SenderTag,
			Date:      date, Text: text, ReplyTo: m.ReplyToMessageID, InTopic: inTopic,
			Reply: m.ReplyToMessageID != 0 || strings.Contains(text, "t.me/"),
		})
	}
	return out, nil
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
