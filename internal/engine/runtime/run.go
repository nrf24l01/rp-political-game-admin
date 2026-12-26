package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/bundle"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Run validates the application schema before calling validate. Provider and
// snapshot failures never trigger a repair. The stage limits come from cfg,
// which is safe to share between concurrent stages.
func Run(ctx context.Context, g Generator, cfg Config, stage string, input any, tools Tools, validate func(json.RawMessage) error) (json.RawMessage, error) {
	return run(ctx, g, cfg, stage, input, tools, validate, nil, nil)
}

// RepairOnce supports the separate editorial review step. Paths and references
// in a review are free text, so only schema-enumerated codes cross over.
func RepairOnce(ctx context.Context, g Generator, cfg Config, stage string, input any, previous, review json.RawMessage, validate func(json.RawMessage) error) (json.RawMessage, error) {
	var report struct {
		Issues []struct {
			Code string `json:"code"`
		}
	}
	if domain.Validate(stage, previous) != nil || domain.Validate("review", review) != nil || json.Unmarshal(review, &report) != nil || len(report.Issues) == 0 {
		return nil, ErrInvalid
	}
	codes, err := json.Marshal(report.Issues)
	if err != nil {
		return nil, ErrInvalid
	}
	return run(ctx, g, cfg, stage, input, nil, validate, previous, codes)
}

func run(ctx context.Context, g Generator, cfg Config, stage string, input any, tools Tools, validate func(json.RawMessage) error, previous, codes json.RawMessage) (result json.RawMessage, err error) {
	stage = strings.ToLower(stage)
	l, prices, err := cfg.stage(stage)
	if err != nil || g == nil {
		return nil, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(metrics.WithStage(ctx, stage), l.Deadline)
	defer cancel()
	metrics.LLMStageDeadline.WithLabelValues(stage).Set(l.Deadline.Seconds())
	metrics.LLMInflight.WithLabelValues(stage).Inc()
	defer metrics.LLMInflight.WithLabelValues(stage).Dec()
	b, err := newBudget(l, prices)
	if err != nil {
		return nil, err
	}
	reg := registry{stage: stage, dispatch: tools, left: l.Calls, seen: make(map[string]json.RawMessage)}
	start := time.Now()
	defer func() {
		// Never log a panic value, model input, raw tool name or validator error.
		if recover() != nil {
			result, err = nil, ErrInvalid
		}
		recordStage(ctx, stage, start, err, b, l.Calls-reg.left)
	}()
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > l.Input*4 {
		return nil, ErrInvalid
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil || data["issues"] != nil || data["previous"] != nil || data["tool_results"] != nil {
		return nil, ErrInvalid
	}
	visibility := stage
	if stage == "review" && string(data["task"]) == `"battle"` {
		visibility = "battle"
	}
	if !safeObject(raw, visibility) {
		return nil, ErrInvalid
	}
	req := Request{Stage: stage, ResponseSchema: domain.Schema(stage), Budget: b, Tools: reg.allowed(), MaxIterations: l.Calls + 1}
	attempt := 0
	if previous != nil {
		data["previous"], data["issues"] = previous, codes
		attempt = 1
	}
	for ; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req.System, req.User, err = bundle.Render(stage, data)
		if err != nil {
			return nil, ErrInvalid
		}
		if attempt == 1 {
			metrics.LLMRepairs.WithLabelValues(stage, "attempted").Inc()
			req.System += "\n" + bundle.Correction()
			req.Tools, req.MaxIterations = nil, 1
		}
		if len(req.System)+len(req.User) > (l.Input-b.prompt)*4 {
			return nil, ErrInvalid
		}
		metrics.LLMContextBytes.WithLabelValues(stage).Observe(float64(len(req.System) + len(req.User)))
		out, err := g.Generate(ctx, req)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			if attempt == 1 {
				metrics.LLMRepairs.WithLabelValues(stage, "error").Inc()
			}
			return nil, disposition(err, ErrTemporary)
		}
		if len(out) > 256<<10 {
			return nil, ErrInvalid
		}
		out = bytes.Trim(out, " \t\n\r")
		code := ""
		switch {
		case !utf8.Valid(out) || !json.Valid(out):
			code = "invalid_json"
		case domain.Validate(stage, out) != nil:
			code = "schema"
		case validate != nil:
			if err := validate(out); err != nil {
				if cause := disposition(err, ErrInvalid); cause != ErrInvalid {
					return nil, cause
				}
				code = "semantic"
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if code == "" {
			if attempt == 1 {
				metrics.LLMRepairs.WithLabelValues(stage, "ok").Inc()
			}
			return out, nil
		}
		if attempt == 1 {
			metrics.LLMRepairs.WithLabelValues(stage, "failed").Inc()
			break
		}
		if code != "invalid_json" && safeObject(out, visibility) {
			data["previous"] = out
		}
		data["issues"] = json.RawMessage(`[{"code":"` + code + `"}]`)
		if len(reg.pages) > 0 {
			data["tool_results"], err = json.Marshal(reg.pages)
			if err != nil {
				return nil, ErrInvalid
			}
		}
	}
	return nil, ErrInvalid
}

func disposition(err, otherwise error) error {
	for _, code := range []error{context.Canceled, context.DeadlineExceeded, ErrStale, ErrTemporary, ErrInvalid} {
		if errors.Is(err, code) {
			return code
		}
	}
	return otherwise
}
