//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/provider"
	"github.com/nrf24l01/rp-political-game-admin/internal/game"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

type botMock struct {
	mu   sync.Mutex
	id   int64
	sent []struct {
		Chat int64
		Text string
	}
}
type llmMock struct {
	mu       sync.Mutex
	requests []string
	battles  int
}

func (b *botMock) server(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var req struct {
			Chat   int64  `json:"chat_id"`
			Text   string `json:"text"`
			Thread int64  `json:"message_thread_id"`
		}
		_ = json.Unmarshal(raw, &req)
		b.mu.Lock()
		b.id++
		id := b.id
		if req.Text != "" {
			b.sent = append(b.sent, struct {
				Chat int64
				Text string
			}{req.Chat, req.Text})
		}
		b.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"message_thread_id":%d,"chat":{"id":%d,"type":"supergroup"},"from":{"id":42,"is_bot":true},"date":%d,"text":%s}}`,
				id, req.Thread, req.Chat, time.Now().Unix(), quoted(req.Text))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			io.WriteString(w, `{"ok":true,"result":[]}`)
		default:
			io.WriteString(w, `{"ok":true,"result":true}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func quoted(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (m *llmMock) server(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		user := ""
		for _, msg := range req.Messages {
			if msg.Role == "user" {
				user = msg.Content
			}
		}
		m.mu.Lock()
		m.requests = append(m.requests, user)
		m.mu.Unlock()
		content := m.reply(user)
		resp := map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "created": time.Now().Unix(), "model": "test",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(s.Close)
	return s
}

type input struct {
	Input struct {
		Source *struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"source"`
		Question  string                      `json:"question"`
		Evidence  []struct{ ID, Text string } `json:"evidence"`
		A         struct{ ID, Text string }   `json:"A"`
		B         struct{ ID, Text string }   `json:"B"`
		State     []domain.Fact               `json:"state"`
		Places    []domain.Place              `json:"places"`
		Candidate any                         `json:"candidate"`
		Country   string                      `json:"country"`
		Profile   string                      `json:"profile"`
	} `json:"input"`
}

func (m *llmMock) reply(user string) string {
	var in input
	_ = json.Unmarshal([]byte(user), &in)
	payload := in.Input
	if payload.Source != nil {
		text := payload.Source.Text
		var effects []map[string]any
		if strings.Contains(text, "охраны нет") {
			effects = append(effects, map[string]any{"subject": "R7", "key": "defense", "op": "set", "value": "none", "quote": text, "at": nil})
		} else if strings.Contains(text, "мост M") {
			effects = append(effects, map[string]any{"subject": "M", "key": "control", "op": "set", "value": "A", "quote": text, "at": nil})
		}
		b, _ := json.Marshal(map[string]any{"effects": effects, "unresolved": []string{}})
		return string(b)
	}
	if payload.Question != "" {
		var refs []string
		for _, e := range payload.Evidence {
			refs = append(refs, e.ID)
		}
		b, _ := json.Marshal(map[string]any{"status": "known", "text": "По публичной истории: R7 у стороны B, мост M у стороны A. Охраны на R7 нет.", "refs": refs})
		return string(b)
	}
	if payload.Country != "" && payload.Profile != "" && payload.Candidate == nil {
		return `{"options":[]}`
	}
	if payload.Candidate != nil {
		return `{"issues":[]}`
	}
	// Battle draft. Only the draft proposes a change; it is proposed in the
	// summary text and never as an unsupported effect, and it is never
	// applied to the world.
	m.mu.Lock()
	m.battles++
	m.mu.Unlock()
	refs := []string{}
	for _, id := range strings.Split(payload.A.ID, ",") {
		if id != "" {
			refs = append(refs, id)
		}
	}
	for _, id := range strings.Split(payload.B.ID, ",") {
		if id != "" {
			refs = append(refs, id)
		}
	}
	summary := "ЧЕРНОВИК_ТОКЕН Предлагается: сторона A заняла район R7, город G остался у B; подтверждений захвата нет."
	if strings.Contains(user, "E102.1") {
		summary = "Повторный расчёт: мост M у A, район R7 у B."
	}
	changes := []map[string]any{}
	b, _ := json.Marshal(map[string]any{
		"outcome": "partial", "summary": summary,
		"sides": []map[string]any{
			{"side": "A", "achieved": []string{}, "failed": []string{}, "breakthroughs": []string{}, "losses": []map[string]any{}, "refs": refs[:min(1, len(refs))]},
			{"side": "B", "achieved": []string{}, "failed": []string{}, "breakthroughs": []string{}, "losses": []map[string]any{}, "refs": refs[min(1, len(refs)):]},
		},
		"damage": []map[string]any{}, "changes": changes, "caveats": []string{"оценка условная"}, "refs": refs,
	})
	return string(b)
}

func (b *botMock) texts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.sent))
	for _, m := range b.sent {
		out = append(out, m.Text)
	}
	return out
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

func TestSection00(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db, _ := testkit.Database(t)
	srv := testkit.Server(t)
	bot := &botMock{}
	botSrv := bot.server(t)
	llm := &llmMock{}
	monitor, err := nats.Connect(srv.ClientURL())
	testkit.Must(t, err)
	t.Cleanup(monitor.Close)
	sub, err := monitor.SubscribeSync("ai.v1.>")
	testkit.Must(t, err)
	testkit.Must(t, monitor.Flush())
	llmSrv := llm.server(t)
	model, err := provider.New(llmSrv.URL, "test", "test", 10*time.Second)
	testkit.Must(t, err)

	t.Cleanup(func() {
		rows, err := db.Query(context.Background(), `select kind,status,coalesce(error_code,''),failures from job order by created_at`)
		if err == nil {
			for rows.Next() {
				var k, st, ec string
				var f int
				_ = rows.Scan(&k, &st, &ec, &f)
				t.Logf("JOB %s %s %s failures=%d", k, st, ec, f)
			}
			rows.Close()
		}
		var pub, total int
		_ = db.QueryRow(context.Background(), `select count(*),count(published_at) from bus_outbox`).Scan(&total, &pub)
		t.Logf("OUTBOX total=%d published=%d", total, pub)
		t.Logf("LLM requests=%d", len(modelRequests(llm)))
		for i, r := range modelRequests(llm) {
			t.Logf("REQ %d: %.300s", i, r)
		}
	})
	cfg := game.Config{Admin: 900, BotID: 42, TZ: "UTC", Cycles: []string{"11:00", "19:00"},
		Step: 5 * time.Minute, Window: 15 * time.Minute, Buffer: 48 * time.Hour, Scenario: "../../data/scenario.json"}
	start := func() (*game.Game, *bus.Bus, *bus.Bus, func()) {
		run, cancelRun := context.WithCancel(t.Context())
		gb := testkit.Connect(t, srv.ClientURL(), "game")
		eb := testkit.Connect(t, srv.ClientURL(), "engine")
		g, err := game.New(db, gb, cfg)
		testkit.Must(t, err)
		testkit.Must(t, g.Init(run))
		// The stub engine answers the event-date subject: the signature date
		// is the current calendar day, so dated posts keep flowing. The
		// subscription lives with the connection, no per-run unsubscribe.
		_, err = eb.NC.Subscribe(bus.EventDateSubject, func(m *nats.Msg) {
			_ = m.Respond([]byte(`{"ok":true,"day":"1936-06-02"}`))
		})
		testkit.Must(t, err)
		g.SetMessenger(telegram.New(botSrv.URL, "42:test"))
		go func() { _ = g.Serve(run) }()
		go func() { _ = engine.Run(run, eb, (&engine.Service{Model: model, Bus: eb}).Workflow) }()
		return g, gb, eb, func() { cancelRun(); time.Sleep(100 * time.Millisecond); gb.NC.Close(); eb.NC.Close() }
	}
	g, gb, eb, stop := start()
	defer func() { stop() }()
	_ = gb
	_ = eb

	var update int64
	upd := func(chat, thread, user, msg int64, text string) {
		update++
		testkit.Must(t, g.Handle(ctx, telegram.Update{ID: update, Message: telegram.Message{
			ID: msg, Chat: chat, Thread: thread, User: user, Text: text, Sent: time.Now(), Title: "1936", Private: chat > 0,
		}}))
	}
	upd(900, 0, 900, 0, "/start")
	upd(-100, 10, 900, 1, "/bind_events")
	upd(-100, 10, 101, 101, "На участке R7 граница оставлена полностью, охраны нет.")
	waitFor(t, "extract R7", func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from effect_set where msg_id=101`).Scan(&n)
		return n > 0
	})
	upd(900, 0, 900, 2, "/ask Есть ли охрана на R7?")
	waitFor(t, "answer", func() bool {
		for _, text := range bot.texts() {
			if strings.Contains(text, "Источники: E101.1") {
				return true
			}
		}
		return false
	})

	// First battle: private draft must not change the world.
	upd(-100, 20, 900, 3, "/battle GB DE")
	upd(-100, 20, 900, 4, "/a Цель — занять район R7. 200 человек.")
	upd(-100, 20, 900, 5, "/b Цель — удержать R7. 100 человек.")
	upd(900, 0, 900, 61, "/secret DE GB до=1936-09-01 ТЕСТ_СЕКРЕТ_МЕТКА")
	upd(900, 0, 900, 62, "/note B1 ТЕСТ_ЗАМЕТКА_МЕТКА")
	upd(-100, 20, 900, 6, "/check")
	waitFor(t, "battle draft", func() bool {
		for _, text := range bot.texts() {
			if strings.Contains(text, "ЧЕРНОВИК_ТОКЕН") {
				return true
			}
		}
		return false
	})
	var control string
	if err := db.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot order by seq desc limit 1)) f
		where f->>'subject'='R7' and f->>'key'='control' and (f->>'until'='' or f->>'until' is null) order by f->>'since' desc limit 1`).Scan(&control); err != nil || control != "B" {
		t.Fatalf("draft changed R7: %q %v", control, err)
	}
	var draftStored int
	_ = db.QueryRow(ctx, `select (select count(*) from pub_revision where body like '%ЧЕРНОВИК_ТОКЕН%') +
		(select count(*) from delivery where public_text like '%ЧЕРНОВИК_ТОКЕН%')`).Scan(&draftStored)
	if draftStored != 0 {
		t.Fatal("draft body was persisted")
	}

	// The host publishes the corrected text; only the bridge changes. The
	// post names GB explicitly, so the bridge fact belongs to side GB.
	upd(-100, 10, 900, 102, "Занят только мост M стороной GB, район R7 удержала сторона B")
	waitFor(t, "bridge extracted", func() bool {
		return strings.Contains(fmt.Sprint(modelRequests(llm)), "мост M")
	})
	waitFor(t, "M control A", func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from snapshot where facts::text like '%"subject": "M"%' and facts::text like '%"value": "A"%'`).Scan(&n)
		return n > 0
	})

	// Restart both processes over the same database and broker.
	stop()
	g2, _, _, stop2 := start()
	defer stop2()
	upd2 := func(chat, thread, user, msg int64, text string) {
		update++
		testkit.Must(t, g2.Handle(ctx, telegram.Update{ID: update, Message: telegram.Message{
			ID: msg, Chat: chat, Thread: thread, User: user, Text: text, Sent: time.Now(), Title: "1936", Private: chat > 0,
		}}))
	}
	upd2(900, 0, 900, 7, "/ask Что известно о мосте M и районе R7?")
	waitFor(t, "answer after restart", func() bool {
		for _, text := range bot.texts() {
			if strings.Contains(text, "мост M у стороны A") {
				return true
			}
		}
		return false
	})

	// A new battle after restart must see the real M fact in its input, not
	// the draft: the scenario's side labels A/B do not match the battle's
	// GB/DE parties, so the filtered state carries no educational SC.* facts.
	upd2(-100, 21, 101, 8, "Цель — занять мост M. 200 человек.")
	upd2(-100, 21, 102, 9, "Цель — удержать R7. 100 человек.")
	upd2(-100, 21, 900, 10, "/check GB DE")
	waitFor(t, "second battle", func() bool {
		m := llm
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.battles >= 2
	})
	reqs := modelRequests(llm)
	var battle string
	for _, req := range reqs {
		if strings.Contains(req, `"pools"`) && strings.Contains(req, `"party_a_name"`) {
			battle = req
		}
	}
	var bsc struct {
		Input struct {
			State []struct {
				Subject string `json:"subject"`
			} `json:"state"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(battle), &bsc); err != nil {
		t.Fatalf("battle input json: %v", err)
	}
	for _, f := range bsc.Input.State {
		if strings.HasPrefix(f.Subject, "SC.") {
			t.Fatalf("battle input state carries a scenario fact %q: %s", f.Subject, battle)
		}
	}
	// The starting summary carries the real events of the sides — the
	// published bridge post — and never a scenario seed or a private draft.
	// Scenario facts stay in the world state; the summary is real posts only.
	var bi struct {
		Input struct {
			Evidence []struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"evidence"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(battle), &bi); err != nil {
		t.Fatalf("battle input json: %v", err)
	}
	sawBridge := false
	for _, e := range bi.Input.Evidence {
		if strings.HasPrefix(e.ID, "SC.") {
			t.Fatalf("starting summary carries a scenario seed source: %s", battle)
		}
		if e.ID == "E102.1" {
			sawBridge = true
			if !strings.Contains(e.Text, "мост M") {
				t.Fatalf("E102.1 text misses мост M: %s", battle)
			}
		}
	}
	if !sawBridge {
		t.Fatalf("starting summary misses the real bridge post E102.1: %s", battle)
	}
	if strings.Contains(battle, "ЧЕРНОВИК_ТОКЕН") {
		t.Fatalf("private draft leaked into the next battle input: %s", battle)
	}
	for {
		msg, err := sub.NextMsg(200 * time.Millisecond)
		if err != nil {
			break
		}
		for _, marker := range []string{"ТЕСТ_СЕКРЕТ_МЕТКА", "ТЕСТ_ЗАМЕТКА_МЕТКА", "ЧЕРНОВИК_ТОКЕН"} {
			if strings.Contains(string(msg.Data), marker) {
				t.Fatalf("private marker %q entered JetStream", marker)
			}
		}
	}
	var secretStored int
	_ = db.QueryRow(ctx, `select count(*) from restricted_note where body='ТЕСТ_СЕКРЕТ_МЕТКА'`).Scan(&secretStored)
	if secretStored != 1 {
		t.Fatal("secret was not stored in its own table")
	}
}

type cancelFunc = func()

func modelRequests(m *llmMock) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.requests...)
}
