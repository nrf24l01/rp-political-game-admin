package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
	"google.golang.org/protobuf/proto"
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

// battleReplies builds a sufficient (two-sided) draft and two one-sided
// drafts that satisfy the production validator: a silent side performed no
// actions — it stays empty, the acting side may still win.
func battleReplies() (string, string) {
	full := `{"outcome":"A","summary":"Сторона A заняла R7.","sides":[
		{"side":"A","achieved":["Занят R7"],"failed":[],"breakthroughs":[],"losses":[],"refs":["T8","E90.1"]},
		{"side":"B","achieved":[],"failed":["R7 потерян"],"breakthroughs":[],"losses":[],"refs":["E90.1"]}],
		"damage":[],"changes":[{"region":"R7","before":"B","after":"A","refs":["E90.1"]}],
		"caveats":[],"refs":["T8","E90.1"]}`
	oneSided := `{"outcome":"A","summary":"Сторона B бездействовала, сторона A заняла R7 без противодействия.","sides":[
		{"side":"A","achieved":["Занят R7"],"failed":[],"breakthroughs":[],"losses":[],"refs":["T8","E90.1"]},
		{"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":[]}],
		"damage":[],"changes":[{"region":"R7","before":"B","after":"A","refs":["E90.1"]}],
		"caveats":["Сторона B не передала вводную."],"refs":["T8","E90.1"]}`
	return full, oneSided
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
	if strings.Contains(m.calls[0].user, `"cutoff"`) {
		t.Fatal("the model must receive the entire conflict without a calculation cutoff")
	}
	for _, want := range []string{`"party_a_name":"Германский рейх"`, `"party_b_name":"Польша"`} {
		if !strings.Contains(m.calls[0].user, want) {
			t.Fatalf("payload missing %s: %.400s", want, m.calls[0].user)
		}
	}
}

// A battle with a side that submitted no inputs keeps the read tools for the
// legitimate clarifications of sources and context, but the packet marks the
// missing side and the review stays tool-free. The model must not search for
// the absent orders: the validator rejects any win for a side without them.
func TestBattleWithoutOneSideRunsToolFree(t *testing.T) {
	_, oneSided := battleReplies()
	m := &capturing{replies: []string{oneSided, `{"issues":[]}`}}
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
	if m.calls[0].tools != 5 {
		t.Fatalf("battle call advertised %d tools, expected 5", m.calls[0].tools)
	}
	for i, c := range m.calls[1:] {
		if c.tools != 0 {
			t.Fatalf("review call %d advertised %d tools, expected none", i, c.tools)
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

// Silence is not insufficient: a side that submitted no inputs performed no
// actions. The battle still judges the acting side against the confirmed
// facts — a one-sided draft may carry a real outcome, and the review stays
// tool-free.
func TestBattleSilentSideKeepsOutcome(t *testing.T) {
	_, oneSided := battleReplies()
	m := &capturing{replies: []string{oneSided, `{"issues":[]}`}}
	svc := &Service{Model: m}
	_, draft, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: battleInput(t, false)})
	if err != nil {
		t.Fatalf("one-sided battle failed: %v", err)
	}
	var d struct {
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal(draft, &d) != nil || d.Outcome != "A" {
		t.Fatalf("one-sided outcome lost: %s", draft)
	}
	if !strings.Contains(m.calls[0].user, `"sides_without_orders":["B"]`) {
		t.Fatalf("missing-side mark absent: %.300s", m.calls[0].user)
	}
}

// The mirror case: only side B submitted, side A is silent — the same rule
// holds with the sides swapped.
func TestBattleSilentSideAKeepsOutcome(t *testing.T) {
	in := domain.Input{
		Context: domain.Context{
			Date: "1936-06-02",
			Evidence: []domain.Source{
				{ID: "T9", Text: "Цель B — удержать R7, группа 100 человек."},
				{ID: "E90.1", Text: "R7 контролирует B."},
			},
			State: []domain.Fact{{Subject: "R7", Key: "control", Value: "B", Ref: "E90.1"}},
		},
		Round: &domain.Round{
			B:      []domain.Source{{ID: "T9", Text: "Цель B — удержать R7, группа 100 человек."}},
			Pools:  []domain.Pool{{ID: "B1", Side: "B", Unit: "people", Max: nil}},
			PartyA: "DE", PartyB: "PL",
		},
	}
	bOnly := `{"outcome":"B","summary":"Сторона A бездействовала, R7 остаётся за стороной B.","sides":[
		{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":[]},
		{"side":"B","achieved":["R7 удержан"],"failed":[],"breakthroughs":[],"losses":[],"refs":["T9","E90.1"]}],
		"damage":[],"changes":[],"caveats":["Сторона A не передала вводную."],"refs":["T9","E90.1"]}`
	payload, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	m := &capturing{replies: []string{bOnly, `{"issues":[]}`}}
	svc := &Service{Model: m}
	_, draft, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: payload})
	if err != nil {
		t.Fatalf("B-only battle failed: %v", err)
	}
	var d struct {
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal(draft, &d) != nil || d.Outcome != "B" {
		t.Fatalf("B-only outcome lost: %s", draft)
	}
	if !strings.Contains(m.calls[0].user, `"sides_without_orders":["A"]`) {
		t.Fatalf("missing-side mark absent: %.300s", m.calls[0].user)
	}
}

// The silent side still stays empty: no refs, no achieved, no losses — the
// model must not invent its actions, and this holds before any review runs,
// so the review-failure fallback cannot slip it through either.
func TestBattleSilentSideStaysEmpty(t *testing.T) {
	full, _ := battleReplies()
	// The two-sided draft gives the silent side B a failed claim and refs.
	m := &capturing{replies: []string{full, full, full}}
	svc := &Service{Model: m}
	if _, _, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: battleInput(t, false)}); !isInvalid(err) {
		t.Fatalf("silent side given actions: %v", err)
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

// The live defect: a read_state can return a newly confirmed control fact the
// start snapshot lacked. The check maps only saw the start state, so a correct
// before from the tool result was rejected and the whole workflow went invalid.
// Tool state now extends the check maps: a confirmed control fact passes, a
// report or unknown fact never does. CheckBattle itself is untouched.
func TestBattleToolStateExtendsControlCheck(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, HTTPPort: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer func() { srv.Shutdown(); srv.WaitForShutdown() }()
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	page, err := json.Marshal(domain.Page{State: []domain.Fact{
		// Confirmed: may drive changes.before.
		{Subject: "R7", Key: "control", Value: "A", Ref: "E91.1", Status: "known"},
		// A report and an unknown value are statements, never state.
		{Subject: "R9", Key: "control", Value: "B", Ref: "E92.1", Status: "report"},
		{Subject: "R9", Key: "control", Value: "unknown", Ref: "E93.1", Status: "known"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(&pb.ReadReply{Code: bus.OK, PageJson: page})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := nc.Subscribe(bus.State, func(msg *nats.Msg) {
		if err := msg.Respond(raw); err != nil {
			t.Errorf("respond: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()

	full, _ := battleReplies()
	// The change is grounded by the tool result (R7 turned A), not by the
	// start state (which still says B): without absorbing tool state the
	// before check fails and the run goes invalid.
	withTool := strings.Replace(full, `"changes":[{"region":"R7","before":"B","after":"A","refs":["E90.1"]}]`,
		`"changes":[{"region":"R7","before":"A","after":"B","refs":["E91.1"]}]`, 1)
	withTool = strings.ReplaceAll(withTool, `"refs":["T8","E90.1"]`, `"refs":["T8","E90.1","E91.1"]`)
	m := &unitToolScripted{toolName: "read_state", toolCall: `{"subjects":["R7"],"keys":["control"]}`,
		replies: []string{withTool, `{"issues":[]}`}}
	svc := &Service{Model: m, Bus: &bus.Bus{NC: nc}, Config: runtime.DefaultConfig()}
	scope := &pb.Scope{JobId: uuid.NewString(), AttemptId: uuid.NewString(), Grant: make([]byte, 32)}
	if _, _, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: scope, InputJson: battleInput(t, true)}); err != nil {
		t.Fatalf("tool-confirmed control must pass the check: %v", err)
	}
}

// scriptedReview answers a fixed script of raw replies and then always
// fails with err, without a Fatal on script exhaustion: a failed review
// session is exactly what these tests drive.
type scriptedReview struct {
	replies []string
	err     error
}

func (m *scriptedReview) Generate(_ context.Context, _ []*schema.Message, _ []*schema.ToolInfo) (*schema.Message, error) {
	if len(m.replies) > 0 {
		r := m.replies[0]
		m.replies = m.replies[1:]
		return schema.AssistantMessage(r, nil), nil
	}
	return nil, m.err
}

// A failed review session must not destroy a valid private draft: an empty
// review answer after a correct battle response returns the original draft
// with the manual-check prefix in its summary, and the raw broken answer
// never leaks into the text.
func TestBattleKeepsDraftWhenReviewFails(t *testing.T) {
	full, _ := battleReplies()
	m := &scriptedReview{replies: []string{full, ``, ``}, err: errors.New("provider down")}
	svc := &Service{Model: m}
	_, draft, err := svc.Workflow(t.Context(), bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: battleInput(t, true)})
	if err != nil {
		t.Fatalf("valid draft lost to a failed review: %v", err)
	}
	var d struct {
		Summary string `json:"summary"`
	}
	if json.Unmarshal(draft, &d) != nil {
		t.Fatalf("draft not JSON: %s", draft)
	}
	if !strings.HasPrefix(d.Summary, "Черновик. Дополнительная проверка ИИ не пройдена — проверьте итог вручную.\n") {
		t.Fatalf("fallback summary prefix missing: %q", d.Summary)
	}
	if !strings.Contains(d.Summary, "Сторона A заняла R7.") {
		t.Fatalf("original summary lost: %q", d.Summary)
	}
}

// The sandbox keeps the strict behavior: a failed review session is an
// error there, never a fallback draft.
func TestSandboxReviewFailureIsStrict(t *testing.T) {
	full, _ := battleReplies()
	m := &scriptedReview{replies: []string{full, ``, ``}, err: errors.New("provider down")}
	svc := &Service{Model: m}
	if _, _, err := svc.sandboxBattle(t.Context(), battleInput(t, true)); err == nil {
		t.Fatal("sandbox accepted a draft with a failed review")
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
