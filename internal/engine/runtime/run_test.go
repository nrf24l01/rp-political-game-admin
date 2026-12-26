package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type generate func(context.Context, Request) (json.RawMessage, error)

func (g generate) Generate(ctx context.Context, req Request) (json.RawMessage, error) {
	return g(ctx, req)
}

const good = `{"status":"unknown","text":"нет данных","refs":[]}`

func TestRepairBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, first, code string
		previous          bool
		checks            int
	}{
		{"markdown", "```json\n" + good + "\n``` PRIVATE", "invalid_json", false, 1},
		{"multiple", good + ` {}`, "invalid_json", false, 1},
		{"schema", `{"status":"wrong"}`, "schema", true, 1},
		{"semantic", good, "semantic", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turns, checks := 0, 0
			model := generate(func(ctx context.Context, req Request) (json.RawMessage, error) {
				turns++
				if _, ok := ctx.Deadline(); !ok || req.Stage != "answer" || !json.Valid(req.ResponseSchema) {
					t.Fatal("missing deadline or output contract")
				}
				if strings.Contains(req.System, "QUESTION") || !strings.Contains(req.User, "QUESTION") {
					t.Fatal("user data crossed roles")
				}
				if turns == 1 {
					return json.RawMessage(tc.first), nil
				}
				var packet struct{ Input map[string]json.RawMessage }
				if json.Unmarshal([]byte(req.User), &packet) != nil ||
					!strings.Contains(string(packet.Input["issues"]), tc.code) ||
					strings.Contains(req.User+req.System, "PRIVATE") || len(req.Tools) != 0 {
					t.Fatal("unsafe or malformed repair")
				}
				prev := packet.Input["previous"]
				if (prev != nil) != tc.previous || tc.previous && prev[0] != '{' {
					t.Fatal("wrong previous candidate")
				}
				return json.RawMessage(good), nil
			})
			result, err := Run(t.Context(), model, Config{}, "answer", map[string]string{"question": "QUESTION"}, nil, func(json.RawMessage) error {
				checks++
				if turns == 1 {
					return errors.New("PRIVATE SQL detail")
				}
				return nil
			})
			if err != nil || turns != 2 || string(result) != good || checks != tc.checks {
				t.Fatalf("turns=%d checks=%d err=%v", turns, checks, err)
			}
		})
	}
}

func TestNestedReviewHasIndependentSessionAndNoThirdAttempt(t *testing.T) {
	var calls []string
	var model generate
	model = func(ctx context.Context, r Request) (json.RawMessage, error) {
		calls = append(calls, r.Stage)
		switch r.Stage {
		case "npc_write":
			return json.RawMessage(`{"text":"публикация","refs":["E1"]}`), nil
		case "review":
			if strings.Contains(r.User, "WRITER_ONLY") || strings.Contains(r.User, "previous") || len(r.Tools) > 0 {
				t.Fatal("review inherited writer context")
			}
			return json.RawMessage(`{"issues":[]}`), nil
		}
		t.Fatal("unexpected stage")
		return nil, nil
	}
	got, err := Run(t.Context(), model, Config{}, "npc_write", map[string]string{"option": "WRITER_ONLY"}, nil, func(candidate json.RawMessage) error {
		if _, err := Run(t.Context(), model, Config{}, "review", map[string]any{"candidate": candidate}, nil, nil); err != nil {
			t.Fatal(err)
		}
		return errors.New("mismatch")
	})
	if got != nil || !errors.Is(err, ErrInvalid) || strings.Join(calls, ",") != "npc_write,review,npc_write,review" {
		t.Fatalf("calls=%v err=%v", calls, err)
	}
}

func TestStageAccess(t *testing.T) {
	for stage, count := range map[string]int{
		"extract": 0, "npc_plan": 6, "npc_select": 0, "npc_write": 0, "battle": 5, "answer": 5, "review": 0,
	} {
		t.Run(stage, func(t *testing.T) {
			model := generate(func(_ context.Context, r Request) (json.RawMessage, error) {
				if len(r.Tools) != count {
					t.Fatalf("got %d tools", len(r.Tools))
				}
				for _, tool := range r.Tools {
					if tool.Name == "read_plans" && stage != "npc_plan" || !json.Valid(tool.Schema) {
						t.Fatalf("bad tool: %s", tool.Name)
					}
				}
				return nil, fmt.Errorf("PRIVATE: %w", ErrTemporary)
			})
			tools := Tools(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				t.Fatal("unexpected read")
				return nil, nil
			})
			_, err := Run(t.Context(), model, Config{}, stage, map[string]string{}, tools, nil)
			if err != ErrTemporary {
				t.Fatal("provider failure must be redacted and retryable")
			}
		})
	}
}

func TestRejectedBeforeGeneration(t *testing.T) {
	model := generate(func(context.Context, Request) (json.RawMessage, error) {
		t.Fatal("unexpected generation")
		return nil, nil
	})
	for _, input := range []any{
		map[string]any{"nested": map[string]string{"grant": "secret"}},
		map[string]string{"restricted": "secret"},
		map[string]string{"user_id": "private"},
		map[string]string{"question": strings.Repeat("x", 100000)},
		map[string]string{"date": "1936-02-31"},
	} {
		if _, err := Run(t.Context(), model, Config{}, "answer", input, nil, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe packet: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Run(ctx, model, Config{}, "answer", struct{}{}, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request: %v", err)
	}
}

func TestEditorialCorrectionUsesOnlyCodes(t *testing.T) {
	calls := 0
	model := generate(func(_ context.Context, req Request) (json.RawMessage, error) {
		calls++
		if strings.Contains(req.User, "PRIVATE") || !strings.Contains(req.User, `"code":"mismatch"`) || len(req.Tools) > 0 {
			t.Error("unsafe correction context")
		}
		return json.RawMessage(`{}`), nil
	})
	issues := json.RawMessage(`{"issues":[{"code":"mismatch","path":"PRIVATE","refs":["PRIVATE"]}]}`)
	_, err := RepairOnce(t.Context(), model, Config{}, "answer", struct{}{}, json.RawMessage(good), issues, nil)
	if calls != 1 || err != ErrInvalid {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestNestedReviewTemporaryErrorsDoNotTriggerCorrection(t *testing.T) {
	calls := 0
	model := generate(func(context.Context, Request) (json.RawMessage, error) {
		calls++
		return json.RawMessage(good), nil
	})
	_, err := Run(t.Context(), model, Config{}, "answer", struct{}{}, nil, func(json.RawMessage) error {
		return fmt.Errorf("private: %w", ErrTemporary)
	})
	if calls != 1 || err != ErrTemporary {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestConfigDeadlinesAreExplicitAndImmutable(t *testing.T) {
	base := DefaultConfig()
	short, err := base.WithDeadlines(map[string]time.Duration{"answer": time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if short.Limits["answer"].Deadline != time.Minute {
		t.Fatal("configured deadline not applied")
	}
	if base.Limits["answer"].Deadline != 35*time.Second {
		t.Fatal("WithDeadlines mutated the receiver or the built-in defaults")
	}
	if got := DefaultConfig().Limits["battle"].Deadline; got != 100*time.Second {
		t.Fatalf("default battle deadline = %v", got)
	}
	if _, err := base.WithDeadlines(map[string]time.Duration{"nope": time.Second}); err == nil {
		t.Fatal("unknown stage accepted")
	}
	if _, err := base.WithDeadlines(map[string]time.Duration{"answer": 0}); err == nil {
		t.Fatal("zero deadline accepted")
	}
	var deadline time.Duration
	model := generate(func(ctx context.Context, _ Request) (json.RawMessage, error) {
		if d, ok := ctx.Deadline(); ok {
			deadline, _ = time.Until(d), true
		}
		return json.RawMessage(good), nil
	})
	if _, err := Run(t.Context(), model, short, "answer", struct{}{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if deadline <= 0 || deadline > time.Minute {
		t.Fatalf("stage deadline = %v", deadline)
	}
	// The zero Config selects the built-in limits, so a Service needs no wiring.
	if _, err := Run(t.Context(), model, Config{}, "answer", struct{}{}, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestNilTransportRejected(t *testing.T) {
	if FromChat(nil) != nil {
		t.Fatal("nil transport wrapped")
	}
	if _, err := Run(t.Context(), FromChat(nil), Config{}, "answer", struct{}{}, nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}
