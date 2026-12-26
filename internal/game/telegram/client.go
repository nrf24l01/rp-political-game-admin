// Package telegram is the only Telegram Bot API adapter. It never logs payloads.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"
)

var ErrRejected = errors.New("telegram_rejected")

const (
	maxBody    = 4 << 20
	maxText    = 4096
	maxRetries = 1
)

type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}
type Out struct {
	Chat, Thread, Reply, Edit int64
	Text                      string
	Buttons                   [][]Button
}
type Message struct {
	ID, Chat, Thread, User, Reply int64
	Text, Title, Topic            string
	Private, Bot, Service         bool
	Unsupported                   bool
	Sent, Edited                  time.Time
	Target                        *Message
}
type Update struct {
	ID int64
	Message
	Callback   string
	CallbackID string
}

type Client struct {
	base  string
	token string
	http  *http.Client
	now   func() time.Time
}

func New(base, token string) *Client {
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	return &Client{
		base: base, token: token,
		http: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		now: time.Now,
	}
}

type envelope struct {
	OK         bool            `json:"ok"`
	Result     json.RawMessage `json:"result"`
	ErrorCode  int             `json:"error_code"`
	Parameters *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (c *Client) call(ctx context.Context, method string, body any, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("telegram %s: encode", method)
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("telegram %s: request", method)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("telegram %s: transport unknown", method)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		_ = resp.Body.Close()
		if err != nil || len(raw) > maxBody {
			return fmt.Errorf("telegram %s: response unknown", method)
		}
		var env envelope
		if json.Unmarshal(raw, &env) != nil {
			return fmt.Errorf("telegram %s: response unknown", method)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			wait := time.Duration(0)
			if env.Parameters != nil {
				wait = time.Duration(env.Parameters.RetryAfter) * time.Second
			}
			if attempt >= maxRetries || wait <= 0 || wait > time.Minute || out == nil && method == "sendMessage" {
				return fmt.Errorf("telegram %s: %w", method, ErrRejected)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		if resp.StatusCode/100 != 2 || !env.OK {
			if resp.StatusCode/100 == 2 || resp.StatusCode/100 == 4 {
				return fmt.Errorf("telegram %s: %w", method, ErrRejected)
			}
			return fmt.Errorf("telegram %s: outcome unknown", method)
		}
		if out == nil || len(env.Result) == 0 {
			return nil
		}
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("telegram %s: receipt unknown", method)
		}
		return nil
	}
}

type chat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}
type user struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}
type topic struct {
	Name string `json:"name"`
}
type apiMessage struct {
	MessageID      int64             `json:"message_id"`
	Thread         int64             `json:"message_thread_id"`
	Date           int64             `json:"date"`
	EditDate       int64             `json:"edit_date"`
	Text           string            `json:"text"`
	Caption        string            `json:"caption"`
	Chat           chat              `json:"chat"`
	From           user              `json:"from"`
	Reply          *apiMessage       `json:"reply_to_message"`
	TopicCreated   *topic            `json:"forum_topic_created"`
	TopicEdited    *topic            `json:"forum_topic_edited"`
	Pinned         *apiMessage       `json:"pinned_message"`
	Voice          json.RawMessage   `json:"voice"`
	Photo          []json.RawMessage `json:"photo"`
	Document       json.RawMessage   `json:"document"`
	Video          json.RawMessage   `json:"video"`
	Audio          json.RawMessage   `json:"audio"`
	VideoNote      json.RawMessage   `json:"video_note"`
	Animation      json.RawMessage   `json:"animation"`
	Sticker        json.RawMessage   `json:"sticker"`
	Poll           json.RawMessage   `json:"poll"`
	Location       json.RawMessage   `json:"location"`
	Contact        json.RawMessage   `json:"contact"`
	NewMembers     []json.RawMessage `json:"new_chat_members"`
	LeftMember     json.RawMessage   `json:"left_chat_member"`
	NewTitle       string            `json:"new_chat_title"`
	NewPhoto       []json.RawMessage `json:"new_chat_photo"`
	GroupCreated   bool              `json:"group_chat_created"`
	SuperCreated   bool              `json:"supergroup_chat_created"`
	ChannelCreated bool              `json:"channel_chat_created"`
	MigrateTo      int64             `json:"migrate_to_chat_id"`
	MigrateFrom    int64             `json:"migrate_from_chat_id"`
	Successful     json.RawMessage   `json:"successful_payment"`
	Invoice        json.RawMessage   `json:"invoice"`
	Story          json.RawMessage   `json:"story"`
}

func (a *apiMessage) message() Message {
	m := Message{
		ID: a.MessageID, Chat: a.Chat.ID, Thread: a.Thread, User: a.From.ID,
		Text: a.Text, Title: a.Chat.Title, Private: a.Chat.Type == "private",
		Bot: a.From.IsBot, Sent: time.Unix(a.Date, 0).UTC(),
	}
	if m.Text == "" {
		m.Text = a.Caption
	}
	if a.EditDate > 0 {
		m.Edited = time.Unix(a.EditDate, 0).UTC()
	}
	if a.Reply != nil {
		m.Reply = a.Reply.MessageID
	}
	for _, t := range []*topic{a.TopicCreated, a.TopicEdited} {
		if t != nil && t.Name != "" {
			m.Topic = t.Name
		}
	}
	if a.Reply != nil && a.Reply.TopicCreated != nil && m.Topic == "" {
		m.Topic = a.Reply.TopicCreated.Name
	}
	if a.Pinned != nil || a.TopicEdited != nil || a.GroupCreated || a.SuperCreated || a.ChannelCreated ||
		a.MigrateTo != 0 || a.MigrateFrom != 0 || len(a.NewMembers) > 0 || len(a.LeftMember) > 0 ||
		a.NewTitle != "" || len(a.NewPhoto) > 0 || len(a.Successful) > 0 || len(a.Invoice) > 0 {
		m.Service = true
	}
	if m.Text == "" && (len(a.Voice) > 0 || len(a.Photo) > 0 || len(a.Document) > 0 || len(a.Video) > 0 ||
		len(a.Audio) > 0 || len(a.VideoNote) > 0 || len(a.Animation) > 0 || len(a.Sticker) > 0 ||
		len(a.Poll) > 0 || len(a.Location) > 0 || len(a.Contact) > 0 || len(a.Story) > 0) {
		m.Unsupported = true
	}
	return m
}

type apiUpdate struct {
	UpdateID int64       `json:"update_id"`
	Message  *apiMessage `json:"message"`
	Edited   *apiMessage `json:"edited_message"`
	Callback *struct {
		ID      string      `json:"id"`
		From    user        `json:"from"`
		Message *apiMessage `json:"message"`
		Data    string      `json:"data"`
	} `json:"callback_query"`
}

func (c *Client) Poll(ctx context.Context, handle func(context.Context, Update) error) error {
	var offset int64
	fails := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		req := map[string]any{"offset": offset, "timeout": 25, "allowed_updates": []string{"message", "edited_message", "callback_query"}}
		var batch []apiUpdate
		err := c.call(ctx, "getUpdates", req, &batch)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fails++
			wait := min(30*time.Second, time.Second<<min(fails, 5))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		fails = 0
		for _, raw := range batch {
			if raw.UpdateID < offset {
				continue
			}
			u := convert(raw)
			if err := handle(ctx, u); err != nil {
				offset = raw.UpdateID
				break
			}
			offset = raw.UpdateID + 1
		}
		if len(batch) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
}

func convert(raw apiUpdate) Update {
	u := Update{ID: raw.UpdateID}
	if raw.Message != nil {
		u.Message = raw.Message.message()
	}
	if raw.Edited != nil {
		u.Message = raw.Edited.message()
	}
	if raw.Callback != nil {
		u.CallbackID = raw.Callback.ID
		u.Callback = raw.Callback.Data
		u.Message = Message{Private: false, User: raw.Callback.From.ID}
		if raw.Callback.Message != nil {
			a := raw.Callback.Message
			u.Message.ID = a.MessageID
			u.Chat = a.Chat.ID
			u.Thread = a.Thread
			u.Title = a.Chat.Title
			u.Private = a.Chat.Type == "private"
			u.Sent = time.Unix(a.Date, 0).UTC()
		}
	}
	if u.Target == nil && strings.HasPrefix(u.Text, "/reconcile") {
		u.Target = reconcileTarget(u.Message, raw)
	}
	return u
}

func reconcileTarget(outer Message, raw apiUpdate) *Message {
	a := raw.Message
	if raw.Edited != nil {
		a = raw.Edited
	}
	if a == nil || a.Reply == nil || outer.Private || !a.Reply.From.IsBot ||
		a.Reply.Chat.ID != a.Chat.ID || a.Reply.MessageID == 0 || a.Reply.Text == "" || a.Reply.Date == 0 ||
		a.Reply.MessageID == a.MessageID {
		return nil
	}
	if a.Thread != a.Reply.Thread {
		return nil
	}
	cmd := strings.Fields(outer.Text)
	if len(cmd) == 0 || (cmd[0] != "/reconcile" && !strings.HasPrefix(cmd[0], "/reconcile@")) {
		return nil
	}
	return &Message{
		ID: a.Reply.MessageID, Chat: a.Reply.Chat.ID, Thread: a.Reply.Thread,
		User: a.Reply.From.ID, Text: a.Reply.Text, Title: a.Reply.Chat.Title,
		Bot: true, Sent: time.Unix(a.Reply.Date, 0).UTC(),
	}
}

type payload struct {
	Chat    int64 `json:"chat_id,omitempty"`
	Thread  int64 `json:"message_thread_id,omitempty"`
	Message int64 `json:"message_id,omitempty"`
	Reply   *struct {
		ID int64 `json:"message_id"`
	} `json:"reply_parameters,omitempty"`
	Text    string `json:"text,omitempty"`
	Buttons *struct {
		Rows [][]Button `json:"inline_keyboard"`
	} `json:"reply_markup,omitempty"`
	Reaction []struct {
		Type  string `json:"type"`
		Emoji string `json:"emoji"`
	} `json:"reaction,omitempty"`
	CallbackID string `json:"callback_query_id,omitempty"`
}

func (c *Client) Send(ctx context.Context, o Out) (Message, error) {
	p := payload{Chat: o.Chat, Thread: o.Thread, Text: o.Text}
	if o.Reply > 0 {
		p.Reply = &struct {
			ID int64 `json:"message_id"`
		}{ID: o.Reply}
	}
	if len(o.Buttons) > 0 {
		p.Buttons = &struct {
			Rows [][]Button `json:"inline_keyboard"`
		}{Rows: o.Buttons}
	}
	method := "sendMessage"
	if o.Edit > 0 {
		method = "editMessageText"
		p.Message = o.Edit
		p.Reply = nil
		p.Thread = 0
	}
	var a apiMessage
	if err := c.call(ctx, method, p, &a); err != nil {
		return Message{}, err
	}
	if a.MessageID == 0 || a.Chat.ID == 0 {
		return Message{}, fmt.Errorf("telegram %s: receipt unknown", method)
	}
	return a.message(), nil
}

func (c *Client) React(ctx context.Context, chatID, messageID int64, emoji string) error {
	p := payload{Chat: chatID, Message: messageID}
	p.Reaction = append(p.Reaction, struct {
		Type  string `json:"type"`
		Emoji string `json:"emoji"`
	}{Type: "emoji", Emoji: emoji})
	return c.call(ctx, "setMessageReaction", p, nil)
}

func (c *Client) Ack(ctx context.Context, id string) error {
	return c.call(ctx, "answerCallbackQuery", payload{CallbackID: id}, nil)
}

// Split preserves text and cuts only on rune boundaries within Telegram's limit.
func Split(text string) []string {
	if text == "" {
		return nil
	}
	if len(utf16.Encode([]rune(text))) <= maxText {
		return []string{text}
	}
	var out []string
	var b strings.Builder
	units := 0
	for _, r := range text {
		n := len(utf16.Encode([]rune{r}))
		if units+n > maxText {
			if b.Len() > 0 {
				out = append(out, b.String())
			}
			b.Reset()
			units = 0
		}
		b.WriteRune(r)
		units += n
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}
