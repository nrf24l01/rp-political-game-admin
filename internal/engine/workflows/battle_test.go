package workflows

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
)

// capturing records every model call: the advertised tools and the user packet.
type capturing struct {
	replies []string
	calls   []capture
}

type capture struct {
	tools int
	user  string
}

func (c *capturing) Generate(_ context.Context, msgs []*schema.Message, infos []*schema.ToolInfo) (*schema.Message, error) {
	c.calls = append(c.calls, capture{tools: len(infos), user: msgs[len(msgs)-1].Content})
	if len(c.replies) == 0 {
		t := &testing.T{}
		t.Fatal("model script exhausted")
	}
	r := c.replies[0]
	c.replies = c.replies[1:]
	return schema.AssistantMessage(r, nil), nil
}

func battleInput(t *testing.T, withSideB bool) []byte {
	t.Helper()
	in := domain.Input{
		Context: domain.Context{
			Date: "1936-06-02",
			Evidence: []domain.Source{
				{ID: "T8", Text: "Цель A — занять R7, группа 200 человек."},
				{ID: "E90.1", Text: "R7 контролирует B."},
			},
			State: []domain.Fact{{Subject: "R7", Key: "control", Value: "B", Ref: "E90.1"}},
		},
		Round: &domain.Round{
			A:      []domain.Source{{ID: "T8", Text: "Цель A — занять R7, группа 200 человек."}},
			Pools:  []domain.Pool{{ID: "A1", Side: "A", Unit: "people", Max: nil}},
			PartyA: "DE", PartyB: "PL",
		},
	}
	if withSideB {
		in.Round.B = []domain.Source{{ID: "T9", Text: "Цель B — удержать R7, группа 100 человек."}}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// battleReplies builds a sufficient (two-sided) and an insufficient (one-sided)
// draft that satisfy the production validator.
func battleReplies() (string, string) {
	full := `{"outcome":"A","summary":"Сторона A заняла R7.","sides":[
		{"side":"A","achieved":["Занят R7"],"failed":[],"breakthroughs":[],"losses":[],"refs":["T8","E90.1"]},
		{"side":"B","achieved":[],"failed":["R7 потерян"],"breakthroughs":[],"losses":[],"refs":["E90.1"]}],
		"damage":[],"changes":[{"region":"R7","before":"B","after":"A","refs":["E90.1"]}],
		"caveats":[],"refs":["T8","E90.1"]}`
	insufficient := `{"outcome":"insufficient","summary":"Вводные стороны B не переданы.","sides":[
		{"side":"A","achieved":["Заявлено занятие R7"],"failed":[],"breakthroughs":[],"losses":[],"refs":["T8"]},
		{"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":[]}],
		"damage":[],"changes":[],"caveats":["Нет приказа стороны B."],"refs":["T8","E90.1"]}`
	return full, insufficient
}

// The packet carries human-readable party names from the entity registry so
// the model names sides by them, not by bare codes.
func TestBattlePayloadCarriesPartyNames(t *testing.T) {
	full, _ := battleReplies()
	m := &capturing{replies: []string{full, `{"issues":[]}`}}
	svc := &Service{Model: m}
	raw := battleInput(t, true)
	var in domain.Input
	if json.Unmarshal(raw, &in) != nil {
		t.Fatal("bad input")
	}
	in.Entities = map[string][]string{"DE": {"Германский рейх"}, "PL": {"Польша"}}
	payload, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: payload}); err != nil {
		t.Fatalf("battle failed: %v", err)
	}
	for _, want := range []string{`"party_a_name":"Германский рейх"`, `"party_b_name":"Польша"`} {
		if !strings.Contains(m.calls[0].user, want) {
			t.Fatalf("payload missing %s: %.400s", want, m.calls[0].user)
		}
	}
}

// A battle with a side that submitted no inputs runs tool-free: no budget is
// spent searching the shared chronicle, and the packet marks the missing side.
func TestBattleWithoutOneSideRunsToolFree(t *testing.T) {
	_, insufficient := battleReplies()
	m := &capturing{replies: []string{insufficient, `{"issues":[]}`}}
	svc := &Service{Model: m}
	_, draft, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: battleInput(t, false)})
	if err != nil {
		t.Fatalf("battle failed: %v", err)
	}
	if len(draft) == 0 {
		t.Fatal("no draft")
	}
	if len(m.calls) < 2 {
		t.Fatalf("expected battle and review calls, got %d", len(m.calls))
	}
	for i, c := range m.calls {
		if c.tools != 0 {
			t.Fatalf("call %d advertised %d tools, expected none", i, c.tools)
		}
	}
	if !strings.Contains(m.calls[0].user, `"sides_without_orders":["B"]`) {
		t.Fatalf("missing-side mark absent: %.300s", m.calls[0].user)
	}
}

// With both sides submitted the battle keeps its read tools.
func TestBattleWithBothSidesKeepsTools(t *testing.T) {
	full, _ := battleReplies()
	m := &capturing{replies: []string{full, `{"issues":[]}`}}
	svc := &Service{Model: m}
	if _, _, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: battleInput(t, true)}); err != nil {
		t.Fatalf("battle failed: %v", err)
	}
	if m.calls[0].tools != 5 {
		t.Fatalf("battle call advertised %d tools, expected 5", m.calls[0].tools)
	}
}

// The validator is not weakened: an absent side may never be given a result.
func TestBattleMissingSideCannotWin(t *testing.T) {
	full, _ := battleReplies()
	m := &capturing{replies: []string{full, full, full}}
	svc := &Service{Model: m}
	if _, _, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: battleInput(t, false)}); !isInvalid(err) {
		t.Fatalf("absent side accepted a win: %v", err)
	}
}

func isInvalid(err error) bool {
	return err != nil && strings.Contains(err.Error(), worker.ErrInvalid.Error())
}

// A two-sided battle carries the full chronicle and state: the shared input
// budget must hold both sides' materials plus the repair payload, while the
// call count and the USD cost cap stay bounded.
func TestBattleInputBudget(t *testing.T) {
	cfg := runtime.DefaultConfig()
	if l := cfg.Limits["battle"]; l.Input < 60000 {
		t.Fatalf("battle input budget = %d, expected at least 60000", l.Input)
	}
	if l := cfg.Limits["battle"]; l.Calls != 10 {
		t.Fatalf("battle call budget = %d, expected 10", l.Calls)
	}
	if cfg.Pricing.MaxStageUSD != 0.10 {
		t.Fatalf("battle stage USD cap = %v, expected 0.10", cfg.Pricing.MaxStageUSD)
	}
}

// A long chronicle digest is shortened per source while every ID, date and
// tag survives, and the marker names the ID so the model can read the
// original through get_sources. The sides' own orders are shortened too,
// with their IDs kept, but the marker never offers get_sources for them.
func TestBattleTruncatesLongHistoryKeepingIDs(t *testing.T) {
	full, _ := battleReplies()
	long := strings.Repeat("Сводка о боях за район. ", 700) // 8400 runes per source: over the digest cap
	in := battleInput(t, true)
	var d domain.Input
	if json.Unmarshal(in, &d) != nil {
		t.Fatal("bad input")
	}
	for i := range d.Evidence {
		d.Evidence[i].Text = long
	}
	d.Evidence[0].Date = "1936-06-02"
	for i := range d.Round.A {
		d.Round.A[i].Text = long
	}
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	m := &capturing{replies: []string{full, `{"issues":[]}`}}
	if _, _, err := (&Service{Model: m}).Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: payload}); err != nil {
		t.Fatalf("battle failed: %v", err)
	}
	user := m.calls[0].user
	if strings.Count(user, "get_sources ") < 2 {
		t.Fatalf("shortened history lost the get_sources markers: %.400s", user)
	}
	if strings.Count(user, "полный текст по ID") < 3 {
		t.Fatalf("shortened side orders lost their ID markers: %.600s", user)
	}
	if strings.Contains(user, strings.Repeat("Сводка о боях за район. ", 700)) {
		t.Fatal("history was not shortened")
	}
	if !strings.Contains(user, `"date":"1936-06-02"`) {
		t.Fatal("dates must travel in sideInput and sourceList")
	}
}
