package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// An empty completion (a length-truncated thinking pass) is retried in the
// same conversation with a short clarification, then the response format
// demotes. The retry stays bounded and budgeted.
func TestEmptyAnswerRetriedWithClarification(t *testing.T) {
	calls := 0
	m := chatModelFunc(func(ctx context.Context, msgs []*schema.Message, infos []*schema.ToolInfo) (*schema.Message, error) {
		calls++
		if calls > 1 {
			var clarified bool
			for _, msg := range msgs {
				if msg.Role == schema.User && strings.Contains(msg.Content, "Предыдущий ответ пуст") {
					clarified = true
				}
			}
			if !clarified {
				t.Fatal("retry without clarification")
			}
		}
		if calls < 3 {
			return &schema.Message{Role: schema.Assistant, Content: ""}, nil
		}
		return &schema.Message{Role: schema.Assistant, Content: good}, nil
	})
	out, err := Run(t.Context(), FromChat(m), Config{}, "answer", struct{}{}, nil, nil)
	if err != nil || calls != 3 || string(out) != good {
		t.Fatalf("calls=%d out=%s err=%v", calls, out, err)
	}
	// After three empty answers the loop gives up with ErrInvalid instead of
	// returning an empty candidate.
	empty := chatModelFunc(func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error) {
		calls++
		return &schema.Message{Role: schema.Assistant, Content: ""}, nil
	})
	calls = 0
	if _, err := Run(t.Context(), FromChat(empty), Config{}, "answer", struct{}{}, nil, nil); err == nil || calls > 8 {
		t.Fatalf("unbounded empty retries: calls=%d err=%v", calls, err)
	}
}

type chatModelFunc func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error)

func (f chatModelFunc) Generate(ctx context.Context, msgs []*schema.Message, infos []*schema.ToolInfo) (*schema.Message, error) {
	return f(ctx, msgs, infos)
}
