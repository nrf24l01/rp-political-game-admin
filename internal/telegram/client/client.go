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

	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// ErrRejected indicates a definite Bot API refusal. Other send errors may mean
// the message arrived but the receipt was lost.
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
	// TopicRenamed is true when the topic name came from
	// forum_topic_edited (a rename): only a rename overwrites the stored
	// name, a reply-chain forum_topic_created name never does.
	TopicRenamed bool
	Sent, Edited time.Time
	Target       *Message
	// AuthorName is the display name of the sender (first+last name from the
	// User object). It is stored with the observed tag for the players table
	// and never used as a tag.
	AuthorName string
	// Tag is the historical sender tag (Message.sender_tag) as Telegram
	// reported it when the message arrived. It is stored with the post and
	// passed to the model context; it never grants permissions. Empty when
	// Telegram did not send one.
	Tag string
}

// GetChatMember returns the current chat membership of one user. It is a
// current-state lookup only: its result is a hint, never history.
func (c *Client) GetChatMember(ctx context.Context, chatID, userID int64) (ChatMember, error) {
	var member struct {
		Status      string `json:"status"`
		Tag         string `json:"tag"`
		CustomTitle string `json:"custom_title"`
	}
	err := c.call(ctx, "getChatMember", map[string]any{
		"chat_id": chatID, "user_id": userID,
	}, &member)
	if err != nil {
		return ChatMember{}, err
	}
	return ChatMember{Status: member.Status, Tag: member.Tag, CustomTitle: member.CustomTitle}, nil
}

// ChatMember is the current membership info of one user in one chat.
// Tag or CustomTitle is the actual display tag to show in the UI as a hint.
type ChatMember struct {
	Status      string
	Tag         string
	CustomTitle string
}

// DisplayName returns the actual tag of the member: the member tag or the
// administrator custom title.
func (m ChatMember) DisplayName() string {
	if m.Tag != "" {
		return m.Tag
	}
	return m.CustomTitle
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
	botID int64
}

func New(base, token string) *Client {
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	id, _, _ := strings.Cut(token, ":")
	botID, _ := strconv.ParseInt(id, 10, 64)
	return &Client{
		base: base, token: token, botID: botID,
		http: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

type envelope struct {
	OK          *bool           `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// notModified reports the documented idempotent edit outcome. The Bot API
// answers 400 with this description when the target already has the text.
func (e envelope) notModified() bool {
	return e.ErrorCode == http.StatusBadRequest && strings.Contains(strings.ToLower(e.Description), "message is not modified")
}

// BotUser is the minimal identity returned by getMe. It is used once at startup
// to prove that the token belongs to the configured bot.
type BotUser struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

// Never retry a missing or contradictory acknowledgement, even on HTTP 429.
func (e envelope) refusal(status int) int {
	if e.OK == nil || *e.OK {
		return 0
	}
	if status/100 == 4 && (e.ErrorCode == 0 || e.ErrorCode == status) {
		return status
	}
	if status/100 == 2 && e.ErrorCode/100 == 4 {
		return e.ErrorCode
	}
	return 0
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
			if ctx.Err() != nil {
				return ctx.Err()
			}
			metrics.Error("telegram", "unknown")
			return fmt.Errorf("telegram %s: transport unknown", method)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		_ = resp.Body.Close()
		if err != nil || len(raw) > maxBody {
			metrics.Error("telegram", "unknown")
			return fmt.Errorf("telegram %s: response unknown", method)
		}
		var env envelope
		if json.Unmarshal(raw, &env) != nil {
			metrics.Error("telegram", "unknown")
			return fmt.Errorf("telegram %s: response unknown", method)
		}
		if env.notModified() {
			// The target already holds the requested state. This is a success,
			// not a refusal, and must not trigger a second send.
			return nil
		}
		if code := env.refusal(resp.StatusCode); code != 0 {
			seconds := env.Parameters.RetryAfter
			if code != http.StatusTooManyRequests || attempt >= maxRetries || seconds < 0 || seconds > 10 {
				metrics.Error("telegram", "rejected")
				return fmt.Errorf("telegram %s: %w", method, ErrRejected)
			}
			select {
			case <-ctx.Done():
				return errors.Join(ErrRejected, ctx.Err())
			case <-time.After(time.Duration(max(seconds, 1)) * time.Second):
			}
			continue
		}
		if resp.StatusCode/100 != 2 || env.OK == nil || !*env.OK || env.ErrorCode != 0 {
			return fmt.Errorf("telegram %s: outcome unknown", method)
		}
		if out == nil {
			// setMessageReaction and answerCallbackQuery return true on success.
			if bytes.Equal(env.Result, []byte("true")) {
				return nil
			}
			return fmt.Errorf("telegram %s: receipt unknown", method)
		}
		if bytes.Equal(env.Result, []byte("null")) || json.Unmarshal(env.Result, out) != nil {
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
	ID          int64  `json:"id"`
	IsBot       bool   `json:"is_bot"`
	Username    string `json:"username"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	CustomTitle string `json:"custom_title"`
}

// displayName renders the person's name from the User object. It is display
// metadata only and never substitutes for the historical sender_tag.
func (u user) displayName() string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	return name
}

type topic struct {
	Name string `json:"name"`
}
type metadata struct {
	MessageID    int64  `json:"message_id"`
	Thread       int64  `json:"message_thread_id"`
	Date         int64  `json:"date"`
	EditDate     int64  `json:"edit_date"`
	Chat         chat   `json:"chat"`
	From         user   `json:"from"`
	TopicCreated *topic `json:"forum_topic_created"`
	TopicEdited  *topic `json:"forum_topic_edited"`
	// SenderTag is the Telegram-level sender tag of the message
	// (https://core.telegram.org/bots/api#message, Message.sender_tag).
	// It is the only historical tag: usernames and custom titles of the User
	// object are current values and must not be presented as historical.
	SenderTag string `json:"sender_tag"`
}

func (a metadata) topicName() string {
	if a.TopicEdited != nil {
		return a.TopicEdited.Name
	}
	if a.TopicCreated != nil {
		return a.TopicCreated.Name
	}
	return ""
}

func (a metadata) message() Message {
	m := Message{ID: a.MessageID, Chat: a.Chat.ID, Thread: a.Thread, User: a.From.ID,
		Private: a.Chat.Type == "private", Bot: a.From.IsBot, AuthorName: a.From.displayName()}
	// The historical tag comes only from the Telegram-level field. A missing
	// value stays empty: the current username or custom title must never be
	// stored as if it were known at the event moment.
	m.Tag = a.SenderTag
	// A rename arrives as forum_topic_edited; the created name rides on
	// the reply chain of later messages. They are stored differently: a
	// rename overwrites, a created name fills a missing name only — a
	// stale reply-chain name must never clobber a rename.
	m.TopicRenamed = a.TopicEdited != nil
	if a.Chat.Type == "group" || a.Chat.Type == "supergroup" {
		m.Title, m.Topic = a.Chat.Title, a.topicName()
	}
	if a.Date > 0 {
		m.Sent = time.Unix(a.Date, 0).UTC()
	}
	if a.EditDate > 0 {
		m.Edited = time.Unix(a.EditDate, 0).UTC()
	}
	return m
}

type routing struct {
	metadata
	Reply *metadata `json:"reply_to_message"`
}

func (a routing) message() Message {
	m := a.metadata.message()
	if r := a.Reply; r != nil {
		m.Reply = r.MessageID
		if !m.Private && m.Topic == "" && r.Chat.Type != "private" && (r.Chat.ID == 0 || r.Chat.ID == m.Chat) {
			m.Topic = r.topicName()
		}
	}
	return m
}

type apiMessage struct {
	routing
	Text           string            `json:"text"`
	Caption        string            `json:"caption"`
	Pinned         *struct{}         `json:"pinned_message"`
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
	m := a.routing.message()
	m.Text = a.Text
	if m.Text == "" {
		m.Text = a.Caption
	}
	if a.Pinned != nil || a.TopicCreated != nil || a.TopicEdited != nil || a.GroupCreated || a.SuperCreated || a.ChannelCreated ||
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
	UpdateID int64           `json:"update_id"`
	Message  json.RawMessage `json:"message"`
	Edited   json.RawMessage `json:"edited_message"`
	Callback *struct {
		ID      string  `json:"id"`
		From    user    `json:"from"`
		Message routing `json:"message"`
		Data    string  `json:"data"`
	} `json:"callback_query"`
}

// Poll acknowledges only the successfully handled prefix, even when update IDs
// have gaps. A failed handler blocks dispatch of the remainder of its batch.
func (c *Client) Poll(ctx context.Context, handle func(context.Context, Update) error) error {
	var offset int64
	const initialDelay = 250 * time.Millisecond
	backoff := initialDelay
	for ctx.Err() == nil {
		req := map[string]any{"offset": offset, "timeout": 25, "limit": 20,
			"allowed_updates": []string{"message", "edited_message", "callback_query"}}
		var batch []apiUpdate
		err := c.call(ctx, "getUpdates", req, &batch)
		if errors.Is(err, ErrRejected) {
			return err
		}
		for _, raw := range batch {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				break
			}
			if raw.UpdateID < offset {
				continue
			}
			var u Update
			u, err = c.convert(raw)
			if err == nil {
				err = handle(ctx, u)
			}
			if err != nil {
				break
			}
			offset = raw.UpdateID + 1
			backoff = initialDelay
		}
		if err != nil || len(batch) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if err != nil {
				backoff = min(backoff*2, 30*time.Second)
			} else {
				backoff = initialDelay
			}
		}
	}
	return ctx.Err()
}

func (c *Client) convert(raw apiUpdate) (Update, error) {
	u := Update{ID: raw.UpdateID}
	if q := raw.Callback; q != nil {
		u.CallbackID, u.Callback = q.ID, q.Data
		u.Message = q.Message.message()
		u.User, u.Bot = q.From.ID, q.From.IsBot
		return u, nil
	}
	data := raw.Message
	if raw.Edited != nil {
		data = raw.Edited
	}
	if data == nil {
		u.Service = true
		return u, nil
	}
	var a apiMessage
	if json.Unmarshal(data, &a) != nil {
		return Update{}, errors.New("telegram: invalid update")
	}
	u.Message = a.message()
	u.Target = c.reconcileTarget(u.Message, a.Reply, data)
	return u, nil
}

func (c *Client) reconcileTarget(outer Message, r *metadata, data []byte) *Message {
	if r == nil || outer.Private || outer.Chat >= 0 || (r.Chat.Type != "group" && r.Chat.Type != "supergroup") ||
		r.Chat.ID != outer.Chat || r.Thread != outer.Thread || r.MessageID <= 0 || r.MessageID == outer.ID ||
		r.Date <= 0 || !r.From.IsBot || r.From.ID <= 0 || r.From.ID != c.botID {
		return nil
	}
	cmd := strings.Fields(outer.Text)
	if len(cmd) == 0 || (cmd[0] != "/reconcile" && !strings.HasPrefix(cmd[0], "/reconcile@")) {
		return nil
	}
	// Decode quoted text only for an explicit public reply to our own post.
	var post struct {
		Reply struct {
			Text string `json:"text"`
		} `json:"reply_to_message"`
	}
	if json.Unmarshal(data, &post) != nil || post.Reply.Text == "" {
		return nil
	}
	target := r.message()
	target.Text = post.Reply.Text
	return &target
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
	if a.MessageID <= 0 || a.Chat.ID == 0 || a.Chat.ID != o.Chat || (o.Edit > 0 && a.MessageID != o.Edit) {
		return Message{}, fmt.Errorf("telegram %s: receipt unknown", method)
	}
	return a.message(), nil
}

// GetMe proves the token identity once at startup. It is never called by a probe.
func (c *Client) GetMe(ctx context.Context) (BotUser, error) {
	var u BotUser
	err := c.call(ctx, "getMe", struct{}{}, &u)
	if err != nil {
		return u, err
	}
	if u.ID <= 0 || !u.IsBot {
		return u, fmt.Errorf("telegram getMe: invalid identity")
	}
	return u, nil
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
	text = strings.ToValidUTF8(text, "\uFFFD")
	var out []string
	start, units := 0, 0
	for i, r := range text {
		n := utf16.RuneLen(r)
		if units+n > maxText {
			out = append(out, text[start:i])
			start, units = i, 0
		}
		units += n
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	return out
}
