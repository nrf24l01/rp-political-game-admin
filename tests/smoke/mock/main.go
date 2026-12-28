// Command mock is a local Telegram Bot API and OpenAI-compatible endpoint for
// smoke and e2e checks. It never talks to the network and records no secrets.
package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type state struct {
	mu       sync.Mutex
	updates  []json.RawMessage
	served   map[int64]bool
	sent     []string
	llmCalls int
	// eventDateCalls counts the raw-text event-date probes: they are
	// distinguishable from every JSON stage because the post tail is sent
	// verbatim, not as a JSON object.
	eventDateCalls int
	badAuth        int
	badPath        int
	msgID          int64
	llmUp          bool
}

func main() {
	st := &state{served: map[int64]bool{}, llmUp: true}
	addr := envOr("MOCK_ADDR", ":8080")
	token := envOr("MOCK_BOT_TOKEN", "42:test-token")
	key := envOr("MOCK_LLM_KEY", "test-key")

	mux := http.NewServeMux()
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
	mux.HandleFunc("/control/sent", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sent": st.sent, "llm_calls": st.llmCalls, "event_date_calls": st.eventDateCalls, "bad_auth": st.badAuth, "bad_path": st.badPath,
		})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/control/llm", func(w http.ResponseWriter, r *http.Request) {
		up := r.URL.Query().Get("up") != "0"
		st.mu.Lock()
		st.llmUp = up
		st.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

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
		switch {
		case !strings.HasPrefix(strings.TrimSpace(user), "{"):
			// The event-date probe sends the raw post tail: only a date in
			// the finishing line counts as the signature. The fixture post
			// carries its date on the last line.
			st.mu.Lock()
			st.eventDateCalls++
			st.mu.Unlock()
			content = `{"date":null,"quote":""}`
			if m := regexp.MustCompile(`(\d{4})-(\d{2})-(\d{2})\s*$`).FindStringSubmatch(strings.TrimRight(user, " \t\n\r")); m != nil {
				if raw, err := json.Marshal(map[string]string{"date": m[1] + "-" + m[2] + "-" + m[3], "quote": lastLine(user)}); err == nil {
					content = string(raw)
				}
			}
		case strings.Contains(user, `"question"`):
			content = `{"status":"unknown","text":"Нет подтверждённых данных.","refs":[]}`
		case strings.Contains(user, `"options"`):
			content = `{"options":[]}`
		case strings.Contains(user, `"issues"`):
			content = `{"issues":[]}`
		}
		st.mu.Lock()
		st.llmCalls++
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-mock", "object": "chat.completion", "created": time.Now().Unix(), "model": "mock",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 5, "completion_tokens": 5, "total_tokens": 10},
		})
	})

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
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"id": 42, "is_bot": true, "username": "smoke"}})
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
			}
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			_ = json.Unmarshal(raw, &body)
			st.mu.Lock()
			st.msgID++
			id := st.msgID
			if body.Edit > 0 {
				id = body.Edit
			}
			st.sent = append(st.sent, body.Text)
			st.mu.Unlock()
			writeJSON(w, map[string]any{"ok": true, "result": map[string]any{
				"message_id": id, "message_thread_id": body.Thread, "chat": map[string]any{"id": body.Chat, "type": "supergroup"},
				"from": map[string]any{"id": 42, "is_bot": true}, "date": time.Now().Unix(), "text": body.Text,
			}})
		default:
			writeJSON(w, map[string]any{"ok": true, "result": true})
		}
	})

	log.Printf("mock listening on %s", addr)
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

// lastLine returns the verbatim finishing line of the post tail: the quote
// the engine must verify against the body.
func lastLine(tail string) string {
	lines := strings.Split(strings.TrimRight(tail, " \t\n\r"), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
