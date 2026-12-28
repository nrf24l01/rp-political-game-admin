// Command mock is the isolated Telegram Bot API and LLM endpoint of the
// replay E2E. It never talks to the real network, keeps the full update and
// reply transcript in memory only, and records no secrets. Unlike the smoke
// mock it supports a resend of an already served update so the duplicate
// suppression of the game itself is exercised.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type sentMsg struct {
	Method string `json:"method"`
	Chat   int64  `json:"chat"`
	Thread int64  `json:"thread"`
	Text   string `json:"text"`
	// MessageID is the id this sendMessage was answered with and
	// ReplyMarkup is the raw inline keyboard payload: both are what a real
	// callback_query needs to reference the bot's own message.
	MessageID   int64           `json:"message_id"`
	ReplyMarkup json.RawMessage `json:"reply_markup,omitempty"`
}

type llmCall struct {
	Stage   string `json:"stage"`
	Request string `json:"request"`
}

// callbackMsg mirrors the callback_query of the Bot API exactly as the game
// consumes it (client.go apiUpdate.Callback): the query id, the presser,
// the bot message the keyboard belongs to and the action-token data.
type callbackMsg struct {
	UpdateID  int64  `json:"update_id"`
	ID        string `json:"id"`
	FromID    int64  `json:"from_id"`
	ChatID    int64  `json:"chat_id"`
	MessageID int64  `json:"message_id"`
	Data      string `json:"data"`
	Answered  bool   `json:"answered"`
}

type state struct {
	mu        sync.Mutex
	updates   []json.RawMessage
	served    map[int64]bool
	sent      []sentMsg
	callbacks []callbackMsg
	llm       []llmCall
	badAuth   int
	badPath   int
	msgID     int64
	llmUp     bool
}

func main() {
	st := &state{served: map[int64]bool{}, llmUp: true}
	addr := envOr("MOCK_ADDR", ":8080")
	token := envOr("MOCK_BOT_TOKEN", "42:replay-token")
	key := envOr("MOCK_LLM_KEY", "replay-key")

	mux := http.NewServeMux()
	// Control plane: load updates, re-queue one update, dump the transcript.
	mux.HandleFunc("/control/push", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var upd struct {
			UpdateID int64 `json:"update_id"`
		}
		if json.Unmarshal(raw, &upd) != nil || upd.UpdateID == 0 {
			http.Error(w, "bad update", http.StatusBadRequest)
			return
		}
		st.mu.Lock()
		st.updates = append(st.updates, append(json.RawMessage{}, raw...))
		st.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/control/resend", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		var q struct {
			UpdateID int64 `json:"update_id"`
		}
		if json.Unmarshal(raw, &q) != nil || q.UpdateID == 0 {
			http.Error(w, "bad update", http.StatusBadRequest)
			return
		}
		st.mu.Lock()
		st.served[q.UpdateID] = false
		st.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/control/sent", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sent": st.sent, "callbacks": st.callbacks, "llm_calls": len(st.llm),
			"bad_auth": st.badAuth, "bad_path": st.badPath,
		})
	})
	mux.HandleFunc("/control/llmlog", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"llm": st.llm})
	})
	mux.HandleFunc("/control/llm", func(w http.ResponseWriter, r *http.Request) {
		up := r.URL.Query().Get("up") != "0"
		st.mu.Lock()
		st.llmUp = up
		st.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })

	// OpenAI-compatible chat endpoint of the fake model provider.
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		up := st.llmUp
		st.mu.Unlock()
		if !up {
			http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			st.mu.Lock()
			st.badAuth++
			st.mu.Unlock()
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		user := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				user = m.Content
			}
		}
		content := `{"effects":[],"unresolved":[]}`
		stage := "extract"
		switch {
		case !strings.HasPrefix(strings.TrimSpace(user), "{"):
			// The event-date probe sends the raw post tail, not JSON. The
			// mock scans only the finishing line for a date signature, the
			// same rule the engine verifies afterwards: a date inside the
			// narrative is not a signature.
			stage = "event_date"
			date, quote := replaySignatureDate(user)
			if date == "" {
				content = `{"date":null,"quote":""}`
			} else {
				if raw, err := json.Marshal(map[string]string{"date": date, "quote": quote}); err == nil {
					content = string(raw)
				}
			}
		case strings.Contains(user, `"candidate"`):
			// The review stage input carries "candidate"; the review schema
			// requires an issues list.
			content = `{"issues":[]}`
			stage = "review"
		case strings.Contains(user, `"party_a"`):
			// A battle payload. The mock answers a schema-valid draw whose
			// refs are real source ids from the payload sides, so the
			// product's own battle rules can accept it.
			var breq struct {
				A struct {
					ID   string   `json:"id"`
					Refs []string `json:"refs"`
				} `json:"A"`
				B struct {
					ID   string   `json:"id"`
					Refs []string `json:"refs"`
				} `json:"B"`
				Evidence []struct {
					ID string `json:"id"`
				} `json:"evidence"`
				Unknown []struct {
					ID string `json:"id"`
				} `json:"unknown"`
				Overrides []struct {
					ID string `json:"id"`
				} `json:"overrides"`
			}
			// The runtime nests the stage payload under "input"; unwrap it.
			var envelope struct {
				Input json.RawMessage `json:"input"`
			}
			raw := json.RawMessage(user)
			if json.Unmarshal([]byte(user), &envelope) == nil && len(envelope.Input) > 0 {
				raw = envelope.Input
			}
			_ = json.Unmarshal(raw, &breq)
			ref := ""
			if len(breq.Evidence) > 0 {
				ref = breq.Evidence[0].ID
			} else if len(breq.Unknown) > 0 {
				ref = breq.Unknown[0].ID
			} else if len(breq.Overrides) > 0 {
				ref = breq.Overrides[0].ID
			}
			if ref == "" {
				if len(breq.A.Refs) > 0 {
					ref = breq.A.Refs[0]
				} else if breq.A.ID != "" {
					ref = strings.Split(breq.A.ID, ",")[0]
				}
			}
			if ref == "" {
				ref = "src-unknown"
			}
			battle := map[string]any{
				"outcome": "draw", "summary": "Бой разобран: перевеса нет, изменений не требуется.",
				"sides": []map[string]any{
					{"side": "A", "achieved": []string{}, "failed": []string{}, "breakthroughs": []string{}, "losses": []map[string]any{}, "refs": []string{ref}},
					{"side": "B", "achieved": []string{}, "failed": []string{}, "breakthroughs": []string{}, "losses": []map[string]any{}, "refs": []string{ref}},
				},
				"damage": []map[string]any{}, "changes": []map[string]any{}, "caveats": []string{}, "refs": []string{ref},
			}
			if raw, err := json.Marshal(battle); err == nil {
				content = string(raw)
			}
			stage = "battle"
		case strings.Contains(user, `"question"`):
			content = `{"status":"unknown","text":"Нет подтверждённых данных.","refs":[]}`
			stage = "answer"
		case strings.Contains(user, `"options"`):
			content = `{"options":[]}`
			stage = "npc_select"
		case strings.Contains(user, `"candidate"`):
			// The review stage input carries "candidate"; it never contains
			// the literal "issues" key, so detect it by that.
			content = `{"issues":[]}`
			stage = "review"
		case strings.Contains(user, `"issues"`):
			content = `{"issues":[]}`
			stage = "review"
		}
		st.mu.Lock()
		st.llm = append(st.llm, llmCall{Stage: stage, Request: user})
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-replay", "object": "chat.completion", "created": time.Now().Unix(), "model": "replay-mock",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 5, "completion_tokens": 5, "total_tokens": 10},
		})
	})

	// Telegram Bot API surface. One update is served per getUpdates call; the
	// game's real offset handling drives the whole transcript through.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasPrefix(path, "/bot") {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(path, "/bot")
		slash := strings.Index(rest, "/")
		if slash <= 0 || rest[:slash] != token {
			st.mu.Lock()
			st.badPath++
			st.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		method := rest[slash+1:]
		switch method {
		case "getMe":
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"id": 42, "is_bot": true, "username": "replay"}})
		case "getUpdates":
			st.mu.Lock()
			batch := make([]json.RawMessage, 0, 1)
			for _, raw := range st.updates {
				var upd struct {
					UpdateID int64 `json:"update_id"`
				}
				_ = json.Unmarshal(raw, &upd)
				if st.served[upd.UpdateID] {
					continue
				}
				st.served[upd.UpdateID] = true
				// Every served callback_query is recorded with its full
				// payload so the driver's press is auditable afterwards.
				var q struct {
					Callback *struct {
						ID   string `json:"id"`
						From struct {
							ID int64 `json:"id"`
						} `json:"from"`
						Message struct {
							MessageID int64 `json:"message_id"`
							Chat      struct {
								ID int64 `json:"id"`
							} `json:"chat"`
						} `json:"message"`
						Data string `json:"data"`
					} `json:"callback_query"`
				}
				if json.Unmarshal(raw, &q) == nil && q.Callback != nil {
					st.callbacks = append(st.callbacks, callbackMsg{UpdateID: upd.UpdateID,
						ID: q.Callback.ID, FromID: q.Callback.From.ID,
						ChatID: q.Callback.Message.Chat.ID, MessageID: q.Callback.Message.MessageID,
						Data: q.Callback.Data})
				}
				batch = append(batch, raw)
				break
			}
			st.mu.Unlock()
			writeJSON(w, map[string]any{"ok": true, "result": batch})
		case "sendMessage", "editMessageText":
			var body struct {
				Chat   int64  `json:"chat_id"`
				Thread int64  `json:"message_thread_id"`
				Edit   int64  `json:"message_id"`
				Text   string `json:"text"`
				// ReplyMarkup keeps the raw inline keyboard payload so the
				// driver can answer with a real callback_query.
				ReplyMarkup json.RawMessage `json:"reply_markup"`
			}
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			_ = json.Unmarshal(raw, &body)
			st.mu.Lock()
			st.msgID++
			id := st.msgID
			if body.Edit > 0 {
				id = body.Edit
			}
			st.sent = append(st.sent, sentMsg{Method: method, Chat: body.Chat, Thread: body.Thread,
				Text: body.Text, MessageID: id, ReplyMarkup: body.ReplyMarkup})
			st.mu.Unlock()
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"message_id": id, "message_thread_id": body.Thread, "chat": map[string]any{"id": body.Chat, "type": "supergroup"},
				"from": map[string]any{"id": 42, "is_bot": true}, "date": time.Now().Unix(), "text": body.Text,
			}})
		case "answerCallbackQuery":
			var body struct {
				ID string `json:"callback_query_id"`
			}
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			_ = json.Unmarshal(raw, &body)
			st.mu.Lock()
			for i := range st.callbacks {
				if st.callbacks[i].ID == body.ID {
					st.callbacks[i].Answered = true
				}
			}
			st.mu.Unlock()
			writeJSON(w, map[string]any{"ok": true, "result": true})
		default:
			writeJSON(w, map[string]any{"ok": true, "result": true})
		}
	})

	log.Printf("replay mock listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// replaySignatureDate scans the finishing line of one post tail for a date
// signature and returns it in the YYYY-MM-DD form with that line verbatim.
// Supported forms: 13.01.1936, 1936-01-13, 13 января 1936. An empty result
// means no usable signature.
func replaySignatureDate(tail string) (string, string) {
	lines := strings.Split(strings.TrimRight(tail, " \t\n\r"), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if last == "" {
		return "", ""
	}
	months := map[string]string{
		"января": "01", "февраля": "02", "марта": "03", "апреля": "04",
		"мая": "05", "июня": "06", "июля": "07", "августа": "08",
		"сентября": "09", "октября": "10", "ноября": "11", "декабря": "12",
	}
	if m := regexp.MustCompile(`(\d{4})-(\d{2})-(\d{2})`).FindStringSubmatch(last); m != nil {
		return fmt.Sprintf("%s-%s-%s", m[1], m[2], m[3]), last
	}
	if m := regexp.MustCompile(`(\d{1,2})[.\-/](\d{1,2})[.\-/](\d{4})`).FindStringSubmatch(last); m != nil {
		return fmt.Sprintf("%s-%02s-%02s", m[3], m[2], m[1]), last
	}
	if m := regexp.MustCompile(`(\d{1,2})\s+([а-яё]+)\s+(\d{4})`).FindStringSubmatch(strings.ToLower(last)); m != nil {
		if mon, ok := months[m[2]]; ok {
			return fmt.Sprintf("%s-%s-%02s", m[3], mon, m[1]), last
		}
	}
	return "", ""
}
