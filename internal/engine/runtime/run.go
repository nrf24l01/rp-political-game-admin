// Package runtime executes one bounded model stage with explicit tools and schema checks.
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"text/template"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/bundle"
)

var ErrInvalid = errors.New("model_stage_invalid")
var ErrTemporary = errors.New("model_stage_temporary")

// Tool is one of the six public read functions exposed to a stage.
type Tool struct {
	Name   string
	Schema json.RawMessage
	Call   func(context.Context, json.RawMessage) (json.RawMessage, error)
}

type Model interface {
	Generate(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error)
}

type limits struct {
	Iterations, Calls         int
	InputTokens, OutputTokens int
	Deadline                  time.Duration
}

var stageLimits = map[string]limits{
	"extract":    {Iterations: 1, Calls: 0, InputTokens: 6000, OutputTokens: 1800, Deadline: 30 * time.Second},
	"npc_plan":   {Iterations: 8, Calls: 6, InputTokens: 14000, OutputTokens: 1800, Deadline: 45 * time.Second},
	"npc_select": {Iterations: 1, Calls: 0, InputTokens: 4000, OutputTokens: 100, Deadline: 15 * time.Second},
	"npc_write":  {Iterations: 1, Calls: 0, InputTokens: 5000, OutputTokens: 700, Deadline: 25 * time.Second},
	"battle":     {Iterations: 12, Calls: 10, InputTokens: 28000, OutputTokens: 4500, Deadline: 100 * time.Second},
	"answer":     {Iterations: 7, Calls: 5, InputTokens: 10000, OutputTokens: 1200, Deadline: 35 * time.Second},
	"review":     {Iterations: 1, Calls: 0, InputTokens: 14000, OutputTokens: 1200, Deadline: 35 * time.Second},
}

// Run performs the whole stage: model, allowed tools, one semantic repair, strict JSON.
// It returns ErrInvalid for untrusted output and ErrTemporary for provider failures.
func Run(ctx context.Context, m Model, stage string, input any, tools []Tool, validate func(string, json.RawMessage) error) (json.RawMessage, error) {
	l, ok := stageLimits[stage]
	if !ok || validate == nil {
		return nil, ErrInvalid
	}
	runCtx, cancel := context.WithTimeout(ctx, l.Deadline)
	defer cancel()

	system, user, err := bundle.Render(stage, input)
	if err != nil {
		return nil, ErrInvalid
	}
	msgs := []*schema.Message{schema.SystemMessage(system), schema.UserMessage(user)}
	infos := make([]*schema.ToolInfo, 0, len(tools))
	for _, t := range tools {
		info, err := bundle.ToolInfo(t.Name, t.Schema)
		if err != nil {
			return nil, ErrInvalid
		}
		infos = append(infos, info)
	}
	calls := 0
	for iter := 0; iter < l.Iterations; iter++ {
		out, err := m.Generate(runCtx, msgs, infos)
		if err != nil {
			if runCtx.Err() != nil {
				return nil, ErrTemporary
			}
			return nil, ErrTemporary
		}
		if out == nil {
			return nil, ErrTemporary
		}
		if len(out.ToolCalls) > 0 {
			if len(infos) == 0 {
				return nil, ErrInvalid
			}
			msgs = append(msgs, out)
			for _, call := range out.ToolCalls {
				calls++
				if calls > l.Calls {
					return nil, ErrInvalid
				}
				tool := find(tools, call.Function.Name)
				if tool == nil {
					return nil, ErrInvalid
				}
				result, err := tool.Call(runCtx, json.RawMessage(call.Function.Arguments))
				if err != nil {
					return nil, ErrTemporary
				}
				if len(result) > 256<<10 {
					return nil, ErrInvalid
				}
				msgs = append(msgs, schema.ToolMessage(string(result), call.ID))
			}
			continue
		}
		content := bytes.TrimSpace([]byte(out.Content))
		if validate(stage, content) == nil {
			return content, nil
		}
		// One semantic repair. The bad candidate is explicitly untrusted.
		repair, err := bundle.RepairPacket(stage, input, string(content))
		if err != nil {
			return nil, ErrInvalid
		}
		repairMsgs := []*schema.Message{schema.SystemMessage(repair.System), schema.UserMessage(repair.User)}
		fixed, err := m.Generate(runCtx, repairMsgs, nil)
		if err != nil {
			return nil, ErrTemporary
		}
		if fixed == nil {
			return nil, ErrInvalid
		}
		body := bytes.TrimSpace([]byte(fixed.Content))
		if validate(stage, body) != nil {
			return nil, ErrInvalid
		}
		return body, nil
	}
	return nil, ErrInvalid
}

func find(tools []Tool, name string) *Tool {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

// Usage is recorded without message text or arguments.
func Usage(msg *schema.Message) (int, int) {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return 0, 0
	}
	return msg.ResponseMeta.Usage.PromptTokens, msg.ResponseMeta.Usage.CompletionTokens
}

var _ = slog.Warn
var _ = template.HTMLEscapeString
