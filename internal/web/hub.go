package web

import (
	"log/slog"
	"sync"
)

// Hub fans out progress events to subscribed SSE clients. Events are small
// JSON payloads: import progress, sandbox battle lifecycle.
type Hub struct {
	mu   sync.Mutex
	subs map[int]chan Event
	next int
}

// Event is one server-sent event.
type Event struct {
	Kind string `json:"kind"` // import_progress, import_done, import_paused, sandbox_started, sandbox_done, sandbox_error
	Data any    `json:"data"`
}

func newHub() *Hub {
	return &Hub{subs: map[int]chan Event{}}
}

// NewHub creates the fan-out used by the game glue to publish import and
// sandbox progress.
func NewHub() *Hub { return newHub() }

func (h *Hub) Subscribe() (int, chan Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	id := h.next
	h.subs[id] = make(chan Event, 16)
	return id, h.subs[id]
}

func (h *Hub) Unsubscribe(id int) {
	h.mu.Lock()
	if ch, ok := h.subs[id]; ok {
		close(ch)
		delete(h.subs, id)
	}
	h.mu.Unlock()
}

func (h *Hub) Publish(kind string, data any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, ch := range h.subs {
		select {
		case ch <- Event{Kind: kind, Data: data}:
		default:
			// Slow subscriber: drop instead of blocking publishers.
			slog.Debug("sse_drop", "subscriber", id, "kind", kind)
		}
	}
}
