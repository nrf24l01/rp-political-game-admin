//go:build integration

package workflows

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
)

// sequenced model: the first Generate returns the battle draft, later calls
// return the empty review, mirroring a real successful battle run.
type sequenced struct{ replies []string }

func (s *sequenced) Generate(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error) {
	if len(s.replies) == 0 {
		return nil, errNoScript
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return schema.AssistantMessage(r, nil), nil
}

var errNoScript = errScripted{}

type errScripted struct{}

func (errScripted) Error() string { return "model script exhausted" }

const battleDraft = `{
  "outcome": "A",
  "summary": "Сторона A заняла участок R7 без боя.",
  "sides": [
    {"side": "A", "achieved": ["Занят R7"], "failed": [], "breakthroughs": ["Проход без сопротивления"],
     "losses": [{"pool": "A1", "category": "combat", "unit": "people", "min": 0, "max": 0, "basis": "Контакта нет.", "refs": ["T8", "E90.1"]}],
     "refs": ["T8", "E90.1"]},
    {"side": "B", "achieved": [], "failed": ["Не удержали R7"], "breakthroughs": [],
     "losses": [{"pool": "B1", "category": "combat", "unit": "people", "min": 0, "max": 0, "basis": "Контакта нет.", "refs": ["T9", "E90.1"]}],
     "refs": ["T9", "E90.1"]}
  ],
  "damage": [],
  "changes": [{"region": "R7", "before": "B", "after": "A", "refs": ["E90.1", "T8", "T9"]}],
  "caveats": ["Оценены только потери данного эпизода."],
  "refs": ["T8", "T9", "E90.1"]
}`

func sandboxInput(t *testing.T) json.RawMessage {
	t.Helper()
	in := domain.Input{
		Context: domain.Context{
			Date: "1936-06-02",
			Evidence: []domain.Source{
				{ID: "T8", Text: "Цель A — занять R7, группа 200 человек."},
				{ID: "T9", Text: "Цель B — удержать R7, группа 100 человек."},
				{ID: "E90.1", Text: "R7 контролирует B.", Country: "DE"},
			},
			State: []domain.Fact{{Subject: "R7", Key: "control", Value: "B", Ref: "E90.1"}},
		},
		Round: &domain.Round{
			A: []domain.Source{{ID: "T8", Text: "Цель A — занять R7, группа 200 человек."}},
			B: []domain.Source{{ID: "T9", Text: "Цель B — удержать R7, группа 100 человек."}},
			Pools: []domain.Pool{
				{ID: "A1", Side: "A", Unit: "people", Max: nil},
				{ID: "B1", Side: "B", Unit: "people", Max: nil},
			},
			PartyA: "DE", PartyB: "PL",
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestSandboxBattleWithProductionACL runs a full sandbox battle against a
// nats-server configured with the real deploy/nats.conf ACL. Both sandbox
// RPC subjects and the game inbox must be usable. The result must be a
// genuine battle JSON: invalid_after_repair is a failure, not a success.
// No JetStream stream is created and no world state changes.
func TestSandboxBattleWithProductionACL(t *testing.T) {
	// Build the production config with substituted credentials.
	raw, err := os.ReadFile("../../../deploy/nats.conf")
	if err != nil {
		t.Skipf("deploy/nats.conf unavailable: %v", err)
	}
	conf := strings.NewReplacer(
		"$NATS_GAME_USER", "game", "$NATS_GAME_PASSWORD", "gpw",
		"$NATS_ENGINE_USER", "engine", "$NATS_ENGINE_PASSWORD", "epw",
	).Replace(string(raw))
	confPath := filepath.Join(t.TempDir(), "nats.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := server.ProcessConfigFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	opts.Host = "127.0.0.1"
	opts.Port = -1
	opts.HTTPPort = -1
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	srv, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer func() { srv.Shutdown(); srv.WaitForShutdown() }()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("server not ready")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	game, err := bus.Connect(ctx, "game", srv.ClientURL(), "game", "gpw")
	if err != nil {
		t.Fatalf("game connect under production ACL: %v", err)
	}
	defer game.NC.Close()
	engine, err := bus.Connect(ctx, "engine", srv.ClientURL(), "engine", "epw")
	if err != nil {
		t.Fatalf("engine connect under production ACL: %v", err)
	}
	defer engine.NC.Close()

	svc := &Service{Model: &sequenced{replies: []string{battleDraft, `{"issues":[]}`}}, Bus: engine, Config: runtime.DefaultConfig()}
	subs, err := svc.SubscribeBattle()
	if err != nil {
		t.Fatalf("sandbox subscribe under production ACL: %v", err)
	}
	defer func() { _ = subs.Unsubscribe() }()
	if err := engine.NC.FlushTimeout(2 * time.Second); err != nil {
		t.Fatal(err)
	}

	// The sandbox must never touch JetStream: record the stream count.
	streamsBefore := jsStreams(t, engine)

	var reply bus.SandboxBattleReply
	if err := game.RequestJSON(ctx, bus.SandboxSubject, &bus.SandboxBattleRequest{Input: sandboxInput(t)}, &reply, 55*time.Second); err != nil {
		t.Fatalf("sandbox battle request: %v", err)
	}
	if !reply.OK {
		t.Fatalf("sandbox battle failed: %s (invalid_after_repair is a failure, not a success)", reply.Error)
	}
	var battle map[string]any
	if json.Unmarshal(reply.Result, &battle) != nil || battle["outcome"] != "A" {
		t.Fatalf("battle result is not a real outcome: %s", reply.Result)
	}
	if _, ok := battle["changes"]; !ok {
		t.Fatalf("battle result missing changes: %s", reply.Result)
	}

	// Tag suggestions RPC: the scripted model must answer a proposal list.
	svc2 := &Service{Model: &sequenced{replies: []string{
		`{"suggestions":[{"tag":"@pl","country":"PL","confidence":0.9,"reason":"тексты о Польше"}]}`,
	}}, Bus: engine, Config: runtime.DefaultConfig()}
	subs2, err := svc2.SubscribeTags()
	if err != nil {
		t.Fatalf("tags subscribe under production ACL: %v", err)
	}
	if err := engine.NC.FlushTimeout(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	if !subs2.IsValid() {
		t.Fatal("tags subscription invalid after flush")
	}
	defer func() { _ = subs2.Unsubscribe() }()
	var tags bus.SandboxTagsReply
	if err := game.RequestJSON(ctx, bus.SandboxTagsSubject, &bus.SandboxTagsRequest{
		Countries: []string{"PL", "DE"},
		Authors:   []bus.SandboxAuthor{{Tag: "@pl", Texts: []string{"Польша мобилизует"}}, {Posts: 3}},
	}, &tags, 55*time.Second); err != nil {
		t.Fatalf("tags request: %v", err)
	}
	if !tags.OK || len(tags.Suggestions) != 1 || tags.Suggestions[0].Country != "PL" {
		t.Fatalf("tags RPC broken: %+v", tags)
	}

	if got := jsStreams(t, engine); got != streamsBefore {
		t.Fatalf("sandbox touched JetStream: streams before %d, after %d", streamsBefore, got)
	}
}

func jsStreams(t *testing.T, b *bus.Bus) int {
	t.Helper()
	names := []string{}
	for name := range b.JS.StreamNames(context.Background()).Name() {
		names = append(names, name)
	}
	return len(names)
}

var _ = errNoScript
