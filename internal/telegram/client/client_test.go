package telegram_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
)

const token = "123:secret-token"

func bot(t *testing.T, handler http.HandlerFunc) *telegram.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Error("expected JSON POST")
		}
		if !strings.HasPrefix(r.URL.Path, "/bot"+token+"/") || r.URL.RawQuery != "" {
			t.Error("wrong Bot API path or unexpected query")
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return telegram.New(server.URL+"/", token)
}

func TestBotMethods(t *testing.T) {
	const result = `{"ok":true,"result":{"message_id":50,"message_thread_id":8,
		"chat":{"id":-10,"type":"supergroup","title":"Game"},"from":{"id":123,"is_bot":true},
		"date":100,"text":"API text","reply_to_message":{"message_id":30,"text":"hidden"}}}`
	cases := []struct {
		method, body, response string
	}{
		{"sendMessage", `{"chat_id":-10,"message_thread_id":8,"reply_parameters":{"message_id":30},
			"text":"<b>plain</b>","reply_markup":{"inline_keyboard":[[{"text":"x","callback_data":"key"}]]}}`, result},
		{"editMessageText", `{"chat_id":-10,"message_id":50,"text":"<b>plain</b>",
			"reply_markup":{"inline_keyboard":[[{"text":"x","callback_data":"key"}]]}}`, result},
		{"setMessageReaction", `{"chat_id":-10,"message_id":50,"reaction":[{"type":"emoji","emoji":"👍"}]}`, `{"ok":true,"result":true}`},
		{"answerCallbackQuery", `{"callback_query_id":"q1"}`, `{"ok":true,"result":true}`},
	}
	var calls atomic.Int32
	client := bot(t, func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(cases) {
			t.Error("unexpected extra request")
			w.WriteHeader(500)
			return
		}
		tc := cases[i]
		var got, want any
		if err := json.Unmarshal([]byte(tc.body), &want); err != nil {
			t.Error(err)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/bot"+token+"/"+tc.method || !reflect.DeepEqual(got, want) {
			t.Errorf("expected %s %v, got %s %v", tc.method, want, r.URL.Path, got)
		}
		_, _ = io.WriteString(w, tc.response)
	})
	out := telegram.Out{Chat: -10, Thread: 8, Reply: 30, Text: "<b>plain</b>",
		Buttons: [][]telegram.Button{{{Text: "x", Data: "key"}}}}
	for _, out.Edit = range []int64{0, 50} {
		msg, err := client.Send(t.Context(), out)
		want := telegram.Message{ID: 50, Thread: 8, Chat: -10, Title: "Game", User: 123, Bot: true,
			Text: "API text", Reply: 30, Sent: time.Unix(100, 0).UTC()}
		if err != nil || !reflect.DeepEqual(msg, want) {
			t.Fatalf("Send: %+v, %v", msg, err)
		}
	}
	if err := client.React(t.Context(), -10, 50, "👍"); err != nil {
		t.Fatal(err)
	}
	if err := client.Ack(t.Context(), "q1"); err != nil {
		t.Fatal(err)
	}
	if int(calls.Load()) != len(cases) {
		t.Fatal("missing request")
	}
}

func TestDeliveryErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		rejected bool
	}{
		{"blocked", 403, `{"ok":false,"error_code":403,"description":"private-marker"}`, true},
		{"api refusal", 200, `{"ok":false,"error_code":400,"description":"private-marker"}`, true},
		{"server failure", 502, `{"ok":false,"error_code":502,"description":"private-marker"}`, false},
		{"API server failure", 200, `{"ok":false,"error_code":500}`, false},
		{"missing status", 200, `{}`, false},
		{"conflicting success", 429, `{"ok":true,"result":{"message_id":7,"chat":{"id":1}},"parameters":{"retry_after":1}}`, false},
		{"invalid response", 200, `private-marker`, false},
		{"truncated", 200, `{"ok":true,"result":{"message_id":7,"text":"private-marker"`, false},
		{"missing receipt", 200, `{"ok":true,"result":{}}`, false},
		{"wrong chat", 200, `{"ok":true,"result":{"message_id":7,"chat":{"id":2}}}`, false},
		{"oversize", 200, `{"ok":true,"result":{"message_id":7,"chat":{"id":1}}}` + strings.Repeat(" ", 4<<20), false},
		{"redirect", 307, ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := bot(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/private-marker")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := client.Send(t.Context(), telegram.Out{Chat: 1, Text: "private-marker"})
			if err == nil || errors.Is(err, telegram.ErrRejected) != tc.rejected || calls.Load() != 1 {
				t.Fatalf("delivery: %v, calls=%d", err, calls.Load())
			}
			checkRedaction(t, err)
		})
	}
}

func TestAckAndReactionRequireTrueReceipt(t *testing.T) {
	client := bot(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"result":false}`)
	})
	for _, err := range []error{client.Ack(t.Context(), "a"), client.React(t.Context(), -5, 1, "👍")} {
		if err == nil || errors.Is(err, telegram.ErrRejected) {
			t.Errorf("expected unknown outcome, got %v", err)
		}
	}
}

func TestTransportErrorRedacted(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	err := telegram.New(server.URL, token).Ack(t.Context(), "private-marker")
	if err == nil || errors.Is(err, telegram.ErrRejected) {
		t.Fatalf("expected unknown outcome, got %v", err)
	}
	checkRedaction(t, err)
}

func checkRedaction(t *testing.T, err error) {
	t.Helper()
	for ; err != nil; err = errors.Unwrap(err) {
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "private-marker") {
			t.Fatal("Telegram error exposed sensitive data")
		}
	}
}

func TestRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter int
		recover    bool
		calls      int32
	}{
		{"retry", 429, 1, true, 2},
		{"API only", 200, 1, true, 2},
		{"exhausted", 429, 1, false, 2},
		{"excessive delay", 429, 3600, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			client := bot(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 && tc.recover {
					_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":7,"chat":{"id":1},"text":"current"}}`)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":%d}}`, tc.retryAfter)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			start := time.Now()
			msg, err := client.Send(ctx, telegram.Out{Chat: 1, Text: "current"})
			if (tc.recover && (err != nil || msg.ID != 7)) || (!tc.recover && !errors.Is(err, telegram.ErrRejected)) || calls.Load() != tc.calls {
				t.Fatalf("rate limit: %v, calls=%d", err, calls.Load())
			}
			if tc.calls > 1 && time.Since(start) < time.Second {
				t.Fatal("ignored retry_after")
			}
		})
	}
}

func TestSplitUTF16(t *testing.T) {
	for _, text := range []string{
		"", strings.Repeat("я", 4096), strings.Repeat("я", 4095) + "😀",
		strings.Repeat("😀", 2048), strings.Repeat("а 🌍\n", 5000),
	} {
		parts := telegram.Split(text)
		if strings.Join(parts, "") != text {
			t.Error("split changed content")
		}
		for _, part := range parts {
			if part == "" || !utf8.ValidString(part) || len(utf16.Encode([]rune(part))) > 4096 {
				t.Error("invalid Telegram message part")
			}
		}
		if len(utf16.Encode([]rune(text))) == 4096 && len(parts) != 1 {
			t.Error("split a message already within the limit")
		}
	}
}
