package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
)

type fakeModel struct {
	replies []*schema.Message
	calls   int
}

func (f *fakeModel) Generate(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error) {
	if f.calls >= len(f.replies) {
		return nil, errors.New("no reply")
	}
	r := f.replies[f.calls]
	f.calls++
	return r, nil
}

func TestUnknownToolRejected(t *testing.T) {
	f := &fakeModel{replies: []*schema.Message{schema.AssistantMessage("", []schema.ToolCall{{ID: "1", Function: schema.FunctionCall{Name: "send_message", Arguments: "{}"}}})}}
	_, err := Run(t.Context(), f, "answer", map[string]string{"question": "?"}, []Tool{{
		Name: "read_state", Schema: domain.Schema("tool_read_state"),
		Call: func(context.Context, json.RawMessage) (json.RawMessage, error) { return []byte(`{}`), nil },
	}}, func(string, json.RawMessage) error { return nil })
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("got %v", err)
	}
	if f.calls != 1 {
		t.Fatal("model called after forbidden tool")
	}
}

func TestOneRepair(t *testing.T) {
	f := &fakeModel{replies: []*schema.Message{
		schema.AssistantMessage("not json", nil),
		schema.AssistantMessage(`{"status":"unknown","text":"нет данных","refs":[]}`, nil),
	}}
	out, err := Run(t.Context(), f, "answer", map[string]string{"question": "?"}, nil, func(_ string, raw json.RawMessage) error {
		return domain.Validate("answer", raw)
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"status":"unknown","text":"нет данных","refs":[]}` || f.calls != 2 {
		t.Fatalf("out=%s calls=%d", out, f.calls)
	}
}
