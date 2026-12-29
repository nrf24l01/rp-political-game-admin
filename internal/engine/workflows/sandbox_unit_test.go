package workflows

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
)

// unitToolScripted advertises the party read tools and answers the first turn
// with a read_map call, mirroring a real model that found tools in its packet.
type unitToolScripted struct {
	toolCall string
	toolName string
	replies  []string
	tools    []int
}

func (m *unitToolScripted) Generate(_ context.Context, _ []*schema.Message, infos []*schema.ToolInfo) (*schema.Message, error) {
	m.tools = append(m.tools, len(infos))
	if m.toolCall != "" && len(infos) > 0 {
		args := m.toolCall
		m.toolCall = ""
		name := m.toolName
		if name == "" {
			name = "read_map"
		}
		return &schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{
			ID:       "call_1",
			Function: schema.FunctionCall{Name: name, Arguments: args},
		}}}, nil
	}
	if len(m.replies) == 0 {
		return nil, errors.New("model script exhausted")
	}
	r := m.replies[0]
	m.replies = m.replies[1:]
	return schema.AssistantMessage(r, nil), nil
}

// The sandbox grant is empty by construction: even with both sides having
// submitted orders the battle must run tool-free — no read_map against the
// party subjects (which the sandbox ACL forbids and which turns a 200 RPC
// into provider_temporary) — and still produce a valid result.
func TestSandboxBattleWithBothSidesRunsToolFree(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, HTTPPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer func() { srv.Shutdown(); srv.WaitForShutdown() }()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("embedded server not ready")
	}
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()

	full, _ := battleReplies()
	m := &unitToolScripted{toolCall: `{"places":["R7"]}`, replies: []string{full, `{"issues":[]}`}}
	svc := &Service{Model: m, Bus: &bus.Bus{NC: nc}, Config: runtime.DefaultConfig()}
	_, result, err := svc.sandboxBattle(t.Context(), battleInput(t, true))
	if err != nil {
		t.Fatalf("sandbox battle failed: %v", err)
	}
	if len(result) == 0 {
		t.Fatal("no sandbox result")
	}
	for i, n := range m.tools {
		if n != 0 {
			t.Fatalf("sandbox call %d advertised %d tools, expected none", i, n)
		}
	}
}
