package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
)

type scripted struct{ reply string }

func (s *scripted) Generate(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error) {
	return schema.AssistantMessage(s.reply, nil), nil
}

func npcReply(t *testing.T, requires []domain.Fact, cause string) string {
	t.Helper()
	opts := []map[string]any{{
		"local_id": "a", "kind": "continue", "action": "Открыть обсуждение известной программы.",
		"refs": []string{"E30.1"}, "requires": requires, "thread": "ES.ports", "cause_ref": cause,
	}}
	b, _ := json.Marshal(map[string]any{"options": opts})
	return string(b)
}

func npcInput(t *testing.T) []byte {
	t.Helper()
	in := domain.Input{
		Context: domain.Context{Date: "1936-06-02", Entities: map[string][]string{"ES.ports": []string{}},
			Evidence: []domain.Source{{ID: "E30.1", Text: "Испания объявила о программе.", Date: "1936-06-02"}},
			State:    []domain.Fact{{Subject: "ES.ports", Key: "stage", Value: "preparation", Ref: "E30.1"}}},
		Country: "ES", Profile: "переговоры",
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNPCPlanRejectsUnmetRequires(t *testing.T) {
	bad := []domain.Fact{{Subject: "ES.ports", Key: "stage", Value: "completed"}}
	s := &Service{Model: &scripted{reply: npcReply(t, bad, "")}}
	_, _, err := s.Workflow(t.Context(), bus.NPC, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: npcInput(t)})
	if !errors.Is(err, worker.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

func TestNPCPlanPivotNeedsCause(t *testing.T) {
	s := &scripted{reply: strings.Replace(npcReply(t, nil, ""), `"continue"`, `"pivot"`, 1)}
	svc := &Service{Model: s}
	_, _, err := svc.Workflow(t.Context(), bus.NPC, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: npcInput(t)})
	if !errors.Is(err, worker.ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

func TestNPCSkipWhenNoOptions(t *testing.T) {
	s := &Service{Model: &scripted{reply: `{"options":[]}`}}
	_, _, err := s.Workflow(t.Context(), bus.NPC, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: npcInput(t)})
	if !errors.Is(err, worker.ErrSkip) {
		t.Fatalf("got %v", err)
	}
}
