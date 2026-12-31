//go:build live

package live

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

	"github.com/cloudwego/eino/schema"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/game"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

type recordingModel struct {
	inner runtime.ChatModel
	t     *testing.T
	mu    sync.Mutex
	users []string
}

func (m *recordingModel) Generate(ctx context.Context, msgs []*schema.Message, tools []*schema.ToolInfo) (*schema.Message, error) {
	var user string
	for _, msg := range msgs {
		if msg.Role == schema.User {
			user = msg.Content
		}
	}
	m.mu.Lock()
	m.users = append(m.users, user)
	m.mu.Unlock()
	start := time.Now()
	out, err := m.inner.Generate(ctx, msgs, tools)
	if err != nil {
		m.t.Logf("MODEL ERR after %s: %v", time.Since(start), err)
		return out, err
	}
	if out != nil {
		toolsUsed := make([]string, 0, len(out.ToolCalls))
		for _, c := range out.ToolCalls {
			toolsUsed = append(toolsUsed, c.Function.Name)
		}
		m.t.Logf("MODEL OK in %s tools=%v content_len=%d", time.Since(start), toolsUsed, len(out.Content))
	}
	return out, err
}

func (m *recordingModel) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.users...)
}

type liveBot struct {
	mu   sync.Mutex
	id   int64
	sent []string
}

func (b *liveBot) start(t *testing.T) *httptest.Server {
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
			b.sent = append(b.sent, req.Text)
		}
		b.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"message_thread_id":%d,"chat":{"id":%d,"type":"supergroup"},"from":{"id":42,"is_bot":true},"date":%d,"text":%s}}`,
				id, req.Thread, req.Chat, time.Now().Unix(), quote(req.Text))
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func quote(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (b *liveBot) texts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string{}, b.sent...)
}

func waitLive(t *testing.T, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestLiveWorkflow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db, _ := testkit.Database(t)
	srv := testkit.Server(t)
	bot := &liveBot{}
	botSrv := bot.start(t)
	inner, limits := providerFor(t)
	model := &recordingModel{inner: inner, t: t}
	cfg := game.Config{Admin: 900, BotID: 42, TZ: "UTC", Cycles: []string{"11:00", "19:00"},
		Step: 5 * time.Minute, Window: 15 * time.Minute, Buffer: 48 * time.Hour, Scenario: "../../data/scenario.json"}
	gb := testkit.Connect(t, srv.ClientURL(), "game")
	eb := testkit.Connect(t, srv.ClientURL(), "engine")
	g, err := game.New(db, gb, cfg)
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(telegram.New(botSrv.URL, "42:live"))
	go func() { _ = g.Serve(ctx) }()
	go func() { _ = engine.RunSandbox(ctx, eb, (&engine.Service{Model: model, Bus: eb, Config: limits})) }()

	t.Cleanup(func() {
		rows, _ := db.Query(context.Background(), `select kind,status,coalesce(error_code,''),failures from job order by created_at`)
		if rows != nil {
			for rows.Next() {
				var k, st, ec string
				var f int
				_ = rows.Scan(&k, &st, &ec, &f)
				t.Logf("JOB %s %s %s failures=%d", k, st, ec, f)
			}
			rows.Close()
		}
	})

	var update int64
	upd := func(chat, thread, user, msg int64, text string) {
		update++
		testkit.Must(t, g.Handle(ctx, telegram.Update{ID: update, Message: telegram.Message{
			ID: msg, Chat: chat, Thread: thread, User: user, Text: text, Sent: time.Now(), Title: "1936", Private: chat > 0,
		}}))
	}
	updTopic := func(chat, thread, user, msg int64, topic, text string) {
		update++
		testkit.Must(t, g.Handle(ctx, telegram.Update{ID: update, Message: telegram.Message{
			ID: msg, Chat: chat, Thread: thread, User: user, Text: text, Sent: time.Now(), Title: "1936", Private: chat > 0,
			Topic: topic,
		}}))
	}
	upd(900, 0, 900, 0, "/start")
	upd(-100, 10, 900, 1, "/bind_events")
	upd(-100, 10, 101, 101, "На участке R7 граница оставлена полностью, охраны нет.\n1936-06-02")
	waitLive(t, "first extract ready", 120*time.Second, func() bool {
		var ready int64
		_ = db.QueryRow(ctx, `select ready from game`).Scan(&ready)
		return ready >= 1
	})
	upd(900, 0, 900, 2, "/ask Есть ли охрана на участке R7?")
	waitLive(t, "answer done", 120*time.Second, func() bool {
		var status string
		_ = db.QueryRow(ctx, `select status from job where kind='answer' order by created_at desc limit 1`).Scan(&status)
		return status == "done"
	})
	answerText := ""
	for _, text := range bot.texts() {
		if strings.Contains(text, "Источники:") {
			answerText = text
		}
	}
	if !strings.Contains(answerText, "E101.1") || !strings.Contains(answerText, "R7") {
		t.Fatalf("real answer lacks source or R7: %q", answerText)
	}
	t.Logf("ANSWER: %s", answerText)

	// First battle: private draft, world unchanged.
	upd(-100, 20, 900, 3, "/battle GB DE")
	upd(-100, 20, 900, 4, "/a Цель — занять участок R7. Группа A1, 200 человек переходит в наступление на R7.")
	upd(-100, 20, 900, 5, "/b Цель — не допустить прохода R7. Группа B1, 100 человек остаётся в городе G до конца раунда и к R7 не выдвигается.")
	upd(-100, 20, 900, 6, "/check")
	waitLive(t, "first battle done", 600*time.Second, func() bool {
		var status, ec string
		_ = db.QueryRow(ctx, `select status,coalesce(error_code,'') from job where kind='battle' order by created_at desc limit 1`).Scan(&status, &ec)
		if status == "failed" || status == "superseded" {
			t.Fatalf("first battle failed: %s", ec)
		}
		return status == "done"
	})
	var draft string
	for _, text := range bot.texts() {
		if strings.HasPrefix(text, "Решение нейронки:\n\n") {
			draft = text
		}
	}
	if draft == "" {
		t.Fatal("no private battle report delivered")
	}
	if len(strings.SplitN(draft, "\n\n", 3)) != 3 || strings.Contains(draft, "Ограничения:") {
		t.Fatal("expected a short private decision with an explanation")
	}
	var control string
	testkit.Must(t, db.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot order by seq desc limit 1)) f
		where f->>'subject'='R7' and f->>'key'='control' and coalesce(f->>'until','')=''`).Scan(&control))
	if control != "B" {
		t.Fatalf("draft changed R7: %q", control)
	}

	// Publication of the corrected text changes only the bridge M.
	upd(-100, 10, 900, 102, "Занят только мост M, район R7 удержала сторона B\n1936-06-02")
	waitLive(t, "bridge facts", 240*time.Second, func() bool {
		var m, r7 string
		_ = db.QueryRow(ctx, `select coalesce((select f->>'value' from jsonb_array_elements(facts->'facts') f where f->>'subject'='M' and f->>'key'='control' and coalesce(f->>'until','')=''),''),
			coalesce((select f->>'value' from jsonb_array_elements(facts->'facts') f where f->>'subject'='R7' and f->>'key'='control' and coalesce(f->>'until','')=''),'') from snapshot order by seq desc limit 1`).Scan(&m, &r7)
		return (m == "A" || m == "unknown") && r7 == "B"
	})

	// Second war: bind the topic by title, publish one dated GB war post and
	// let the real intake record it twice — once in the chronicle
	// (pub_revision) and once as a war input (battle_input). The war post
	// carries its signature date on the final line: the date probe accepts
	// the post only with a verified date, and the battle model input must
	// carry its source id E7.1 and never a SC.* demo fact.
	_, err = db.Exec(ctx, `update country set player_id=101 where code='GB'`)
	testkit.Must(t, err)
	upd(-100, 21, 101, 7, "Сводка группы A1: GB наступает на участке R7\n1936-06-02")
	updTopic(-100, 21, 900, 8, "Британия против Германии", "/bind_war")
	// The war post's extract must have applied before the calculation: the
	// battle evidence is built from the snapshot's source map, which only
	// carries E7.1 after its extract job has settled.
	waitLive(t, "war post recorded", 240*time.Second, func() bool {
		var rev, inputs, extract int
		_ = db.QueryRow(ctx, `select
			(select count(*) from pub_revision where msg_id=7 and not voided),
			(select count(*) from battle_input where msg_id=7),
			(select count(*) from job where kind='extract' and meta->>'Msg'='7'
			 and status in ('accepted','done'))`).Scan(&rev, &inputs, &extract)
		return rev >= 1 && inputs >= 1 && extract >= 1
	})
	upd(-100, 21, 900, 10, "/resolve")
	waitLive(t, "second battle done", 600*time.Second, func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from job where kind='battle' and status='done'`).Scan(&n)
		if n >= 2 {
			return true
		}
		var status, ec string
		_ = db.QueryRow(ctx, `select status,coalesce(error_code,'') from job where kind='battle' order by created_at desc limit 1`).Scan(&status, &ec)
		if status == "failed" {
			t.Fatalf("second battle failed: %s", ec)
		}
		return false
	})
	var battleInput string
	for _, msg := range model.snapshot() {
		if strings.Contains(msg, `"pools"`) && strings.Contains(msg, `"party_a_name"`) {
			battleInput = msg
		}
	}
	// The second battle's evidence carries the real war summary E7.1 and
	// never an SC.* demo source: the demo facts of the training scenario
	// stay in the state, the evidence must not carry them. The runtime
	// nests the stage payload under "input".
	var battleEnvelope struct {
		Input struct {
			Evidence []struct {
				ID string `json:"id"`
			} `json:"evidence"`
		} `json:"input"`
	}
	if err := json.Unmarshal([]byte(battleInput), &battleEnvelope); err != nil {
		t.Fatalf("battle input is not JSON: %v: %.500s", err, battleInput)
	}
	warPost, demo := false, false
	for _, src := range battleEnvelope.Input.Evidence {
		switch {
		case src.ID == "E7.1":
			warPost = true
		case strings.HasPrefix(src.ID, "SC."):
			demo = true
		}
	}
	if !warPost {
		t.Fatalf("second battle evidence lost the war post E7.1: %.500s", battleInput)
	}
	if demo {
		t.Fatal("SC.* demo source entered the second battle evidence")
	}

	// One NPC slot: real plan/select/write/review through the Game tools.
	g.Now = func() time.Time { return time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC) }
	_, err = db.Exec(ctx, `update game set enabled_at=now()`)
	testkit.Must(t, err)
	// ES is a free NPC country of the scenario; the schedule only starts
	// slots for countries with npc_enabled set.
	_, err = db.Exec(ctx, `update country set npc_enabled=true where code='ES'`)
	testkit.Must(t, err)
	_, err = db.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status,generation)
		values(1,'2036-01-01',0,'ES',now(),'waiting',0)`)
	testkit.Must(t, err)
	g.TickNPC(ctx)
	waitLive(t, "npc prepared", 600*time.Second, func() bool {
		var status, ec string
		_ = db.QueryRow(ctx, `select status,coalesce(error_code,'') from job where kind='npc' order by created_at desc limit 1`).Scan(&status, &ec)
		if status == "failed" || status == "superseded" {
			t.Fatalf("npc job failed: %s", ec)
		}
		return status == "accepted" || status == "done"
	})
	g.TickNPC(ctx)
	waitLive(t, "npc published", 120*time.Second, func() bool {
		var n int
		_ = db.QueryRow(ctx, `select count(*) from pub_revision where origin='npc'`).Scan(&n)
		return n >= 1
	})
	var npcText string
	testkit.Must(t, db.QueryRow(ctx, `select body from pub_revision where origin='npc' order by seq desc limit 1`).Scan(&npcText))
	if !strings.Contains(npcText, "Испания") || len([]rune(npcText)) < 50 {
		t.Fatalf("unexpected NPC text: %q", npcText)
	}
	t.Logf("NPC: %.500s", npcText)

	var _ = pb.Kind_KIND_BATTLE
	var _ = bus.Bundle
}
