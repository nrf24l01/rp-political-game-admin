// Package runtime executes one independent model stage, including at most one
// correction. A request carries instructions, data and capabilities only; the
// stage limits arrive as an explicit immutable Config, never package state.
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/bundle"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Only these dispositions leave the model boundary.
var (
	ErrInvalid   = errors.New("model_stage_invalid")
	ErrTemporary = errors.New("model_stage_temporary")
	ErrStale     = errors.New("stale_snapshot")
	// ErrFormat denotes an explicit refusal of the requested response format.
	ErrFormat = errors.New("unsupported_response_format")
)

// ChatModel is the single-turn transport implemented by the provider and by
// test doubles. FromChat adds the controlled stage loop around one call.
type ChatModel interface {
	Generate(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error)
}

// Generator produces one candidate in a fresh session. Implementations may
// invoke the bounded read functions carried by Request while gathering evidence.
type Generator interface {
	Generate(context.Context, Request) (json.RawMessage, error)
}

// Tools is bound to the current grant by the workflow, never by the model.
type Tools func(context.Context, string, json.RawMessage) (json.RawMessage, error)

// Request contains only this stage's instructions, data and capabilities.
type Request struct {
	Stage, System, User string
	ResponseSchema      json.RawMessage
	Tools               []Tool
	MaxIterations       int
	Budget              *Budget
}

// Turn contains provider options for one call, never any user data.
type Turn struct {
	OutputLimit int
	Schema      json.RawMessage
	JSONOnly    bool
}

type turnKey struct{}

// TurnOptions bridges the single-turn transport without serializing control
// fields into the model's messages.
func TurnOptions(ctx context.Context) Turn {
	t, _ := ctx.Value(turnKey{}).(Turn)
	return t
}

type chatSession struct{ chat ChatModel }

// FromChat keeps all conversation state local to a single Generate call. A nil
// transport returns a nil Generator, which Run rejects before any work.
func FromChat(m ChatModel) Generator {
	if m == nil {
		return nil
	}
	return chatSession{m}
}

func (s chatSession) Generate(ctx context.Context, r Request) (json.RawMessage, error) {
	if r.Budget == nil || r.MaxIterations < 1 {
		return nil, ErrInvalid
	}
	// The parent-attempt holder belongs to this call: the HTTP transport
	// notes every response's attempt id into it, so tool-call records link
	// to the exact attempt that produced them. Installed here, locally, so
	// the application never has to know about it.
	ctx = llmlog.WithParent(ctx)
	var infos []*schema.ToolInfo
	allowed := make(map[string]Tool)
	for _, t := range r.Tools {
		info, err := bundle.ToolInfo(t.Name, t.Schema)
		if err != nil || t.Call == nil {
			return nil, ErrInvalid
		}
		infos = append(infos, info)
		allowed[t.Name] = t
	}
	msgs := []*schema.Message{schema.SystemMessage(r.System), schema.UserMessage(r.User)}
	const (
		strict = iota
		gather
		object
		plain
	)
	format := strict
	left := r.MaxIterations - 1
	ids := map[string]bool{}
	empty := 0
	// At most two rejected format probes and one tool-free fallback final
	// in addition to the normal bounded conversation.
	for range r.MaxIterations + 3 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if left == 0 || format == object || format == plain {
			infos = nil
		}
		turn := Turn{JSONOnly: format == object}
		if format == strict {
			turn.Schema = r.ResponseSchema
		} else {
			msgs[0] = schema.SystemMessage(r.System + "\nJSON Schema ответа:\n" + string(r.ResponseSchema))
		}
		out, err := s.turn(ctx, r, msgs, infos, turn)
		if errors.Is(err, ErrFormat) {
			switch format {
			case strict:
				format = object
				if len(infos) > 0 && len(msgs) == 2 {
					format = gather
				}
			case object:
				format = plain
			default:
				return nil, ErrInvalid
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(out.ToolCalls) == 0 {
			if format == gather {
				format = object
				continue
			}
			// A reasoning model can spend its whole completion cap before the
			// first content token and answer with an empty message (a length
			// truncation of thinking). An empty candidate is never valid: one
			// bounded retry with a short clarification stays in the same
			// conversation and budget, then the format demotes.
			if strings.TrimSpace(out.Content) == "" {
				switch empty {
				case 0:
					if format == strict {
						format = object
					}
				case 1:
					if format == object {
						format = plain
					}
				default:
					return json.RawMessage(out.Content), nil
				}
				empty++
				msgs = append(msgs, schema.UserMessage("Предыдущий ответ пуст. Верни только итоговый JSON-объект результата по схеме, без рассуждений."))
				continue
			}
			return json.RawMessage(out.Content), nil
		}
		if len(infos) == 0 || len(out.ToolCalls) > left {
			return nil, ErrInvalid
		}
		// Check the entire batch before making any grant-bound request.
		for _, call := range out.ToolCalls {
			if call.ID == "" || len(call.ID) > 256 || ids[call.ID] || allowed[call.Function.Name].Call == nil {
				metrics.LLMToolCalls.WithLabelValues(r.Stage, "unknown", "forbidden").Inc()
				return nil, ErrInvalid
			}
			ids[call.ID] = true
		}
		left -= len(out.ToolCalls)
		// Strip auxiliary text, reasoning, logprobs and vendor metadata.
		msgs = append(msgs, schema.AssistantMessage("", out.ToolCalls))
		// The parent HTTP attempt of these tool calls is the response they
		// arrived in; the recorder is optional and never blocks the stage.
		journal := llmlog.RecorderOf(ctx)
		parent := llmlog.ParentOf(ctx)
		for _, call := range out.ToolCalls {
			args := json.RawMessage(call.Function.Arguments)
			var toolAttempt string
			if journal != nil {
				toolAttempt = journal.BeginTool(ctx, r.Stage, call.Function.Name, call.ID, parent, string(args))
			}
			toolStart := time.Now()
			page, err := allowed[call.Function.Name].Call(ctx, args)
			if journal != nil && toolAttempt != "" {
				status, errMsg := "ok", ""
				switch {
				case errors.Is(err, context.DeadlineExceeded):
					status, errMsg = "timeout", err.Error()
				case err != nil:
					status, errMsg = "error", err.Error()
				case toolFailurePage(page):
					// The registry reports limit, invalid arguments and
					// unavailable reads as error pages with a nil error;
					// the conversation still continues with that page.
					status = "error"
				}
				journal.FinishTool(ctx, toolAttempt, r.Stage, call.Function.Name, call.ID, parent,
					status, string(args), string(page), errMsg, time.Since(toolStart))
			}
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, schema.ToolMessage(string(page), call.ID))
		}
		if format == gather && left == 0 {
			format = object
		}
	}
	return nil, ErrInvalid
}

// toolFailurePage recognizes the exact error pages the tool registry
// returns instead of a Go error. Only these three literals qualify: a model
// answer that merely looks like them is a page, not a failure, and the
// conversation semantics never change.
func toolFailurePage(page json.RawMessage) bool {
	switch string(bytes.TrimSpace(page)) {
	case `{"error":"limit"}`, `{"error":"invalid_arguments"}`, `{"error":"not_available"}`:
		return true
	}
	return false
}

func (s chatSession) turn(ctx context.Context, r Request, msgs []*schema.Message, infos []*schema.ToolInfo, opts Turn) (*schema.Message, error) {
	size := len(opts.Schema)
	for _, msg := range msgs {
		size += messageBytes(msg)
	}
	for i, info := range infos {
		size += len(info.Desc) + len(r.Tools[i].Schema) + len(info.Name)
	}
	estimate := (size + 2) / 3
	limit, err := r.Budget.Limit(estimate)
	if err != nil {
		return nil, err
	}
	opts.OutputLimit = limit
	start := time.Now()
	out, err := s.chat.Generate(context.WithValue(ctx, turnKey{}, opts), msgs, infos)
	metrics.LLMDuration.WithLabelValues(r.Stage).Observe(time.Since(start).Seconds())
	if err != nil || out == nil {
		metrics.LLMCalls.WithLabelValues(r.Stage, "error").Inc()
		if err == nil {
			err = ErrTemporary
		}
		return nil, err
	}
	metrics.LLMCalls.WithLabelValues(r.Stage, "ok").Inc()
	input, output := Usage(out)
	if input < 0 || output < 0 || output > limit {
		return nil, ErrInvalid
	}
	metrics.LLMTokens.WithLabelValues(r.Stage, "prompt").Add(float64(input))
	metrics.LLMTokens.WithLabelValues(r.Stage, "completion").Add(float64(output))
	cost, _ := out.Extra["usage.cost"].(float64)
	if err := r.Budget.Charge(input, output, estimate, (messageBytes(out)+2)/3, cost); err != nil {
		return nil, err
	}
	return out, nil
}

func messageBytes(msg *schema.Message) int {
	n := len(msg.Content) + len(msg.ToolCallID) + 12
	for _, call := range msg.ToolCalls {
		n += len(call.Function.Name) + len(call.Function.Arguments) + len(call.ID) + 30
	}
	return n
}

// Usage returns reported token counts only, without synthetic estimates.
func Usage(msg *schema.Message) (int, int) {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return 0, 0
	}
	return msg.ResponseMeta.Usage.PromptTokens, msg.ResponseMeta.Usage.CompletionTokens
}

func recordStage(ctx context.Context, stage string, start time.Time, err error, b *Budget, tools int) {
	result, code := "ok", ""
	if err != nil {
		result, code = "error", "provider"
		if errors.Is(err, ErrInvalid) {
			code = "invalid"
		} else if errors.Is(err, ErrStale) {
			code = "stale"
		}
	}
	jobID, attemptID := audit.JobIDs(ctx)
	audit.Stage(stage, jobID, attemptID, result, code, time.Since(start).Milliseconds(), b.prompt, b.completion, b.cost, tools)
}
