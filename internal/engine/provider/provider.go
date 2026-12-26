// Package provider supplies the single-turn Eino OpenAI model.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type client struct {
	config                openai.ChatModelConfig
	inputCost, outputCost float64
	healthy               atomic.Bool
}

// New builds the chat transport. Existing callers can supply a timeout.
func New(base, key, name string, timeout ...time.Duration) (runtime.ChatModel, error) {
	var d time.Duration
	if len(timeout) > 0 {
		d = timeout[0]
	}
	return NewConfigured(base, key, name, d, "", 0, 0)
}

// NewConfigured validates configuration locally. Only the HTTP transport is
// shared; messages, tool bindings and response formats are private to each call.
func NewConfigured(base, key, name string, timeout time.Duration, effortName string, inputPer1M, outputPer1M float64) (runtime.ChatModel, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(name) == "" {
		return nil, errors.New("invalid_model_config")
	}
	metrics.ModelInfo.Reset()
	metrics.ModelInfo.WithLabelValues(name, u.Host).Set(1)
	if timeout <= 0 {
		timeout = 240 * time.Second
	}
	var effort openai.ReasoningEffortLevel
	switch strings.ToLower(effortName) {
	case "low":
		effort = openai.ReasoningEffortLevelLow
	case "medium":
		effort = openai.ReasoningEffortLevelMedium
	case "high":
		effort = openai.ReasoningEffortLevelHigh
	}
	c := &client{inputCost: inputPer1M, outputCost: outputPer1M, config: openai.ChatModelConfig{
		APIKey: key, BaseURL: strings.TrimRight(base, "/"), Model: name, ReasoningEffort: effort,
		HTTPClient: &http.Client{
			Transport: transport{}, Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}}
	c.healthy.Store(true)
	return c, nil
}

// Healthy reports whether the last provider call was accepted. It is updated
// only by real calls; probes do not spend model budget.
func Healthy(m runtime.ChatModel) bool {
	if h, ok := m.(interface{ Healthy() bool }); ok {
		return h.Healthy()
	}
	return true
}

func (c *client) Healthy() bool { return c.healthy.Load() }

// Bound responses before Eino deserializes them. Never pass an upstream error
// body, redirect Location or provider-authored error code to the workflow.
type transport struct{}

func (transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		metrics.Error("llm", "unavailable")
		return nil, runtime.ErrTemporary
	}
	if resp.StatusCode == http.StatusOK {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 512<<10)
		return resp, nil
	}
	defer resp.Body.Close()
	switch status := resp.StatusCode; {
	case status == 400 || status == 422:
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		text := strings.ToLower(string(raw))
		if strings.Contains(text, "response_format") || strings.Contains(text, "json_schema") ||
			strings.Contains(text, "json object") || strings.Contains(text, "json schema") {
			return nil, runtime.ErrFormat
		}
	case status == 429:
		metrics.Error("llm", "rate_limit")
		return nil, runtime.ErrTemporary
	case status == 408 || status == 409 || status >= 500:
		metrics.Error("llm", "gateway")
		return nil, runtime.ErrTemporary
	case status == 401 || status == 403:
		metrics.Error("llm", "forbidden")
		return nil, runtime.ErrInvalid
	}
	metrics.Error("llm", "invalid")
	return nil, runtime.ErrInvalid
}

func (c *client) Generate(ctx context.Context, msgs []*schema.Message, infos []*schema.ToolInfo) (*schema.Message, error) {
	ctx = callbacks.InitCallbacks(ctx, nil)
	opts := runtime.TurnOptions(ctx)
	cfg := c.config
	stage := metrics.Stage(ctx)
	switch {
	case len(opts.Schema) > 0:
		var output jsonschema.Schema
		if json.Unmarshal(opts.Schema, &output) != nil {
			return nil, runtime.ErrInvalid
		}
		subset(&output)
		cfg.ResponseFormat = &openai.ChatCompletionResponseFormat{Type: openai.ChatCompletionResponseFormatTypeJSONSchema,
			JSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{Name: stage, JSONSchema: &output, Strict: true}}
	case opts.JSONOnly || opts.OutputLimit == 0 && len(infos) == 0:
		cfg.ResponseFormat = &openai.ChatCompletionResponseFormat{Type: openai.ChatCompletionResponseFormatTypeJSONObject}
	}
	cfg.ExtraFields = map[string]any{"store": false}
	if opts.OutputLimit > 0 {
		cfg.MaxCompletionTokens = &opts.OutputLimit
	}
	chat, err := openai.NewChatModel(ctx, &cfg)
	if err != nil {
		return nil, runtime.ErrInvalid
	}
	out, err := chat.Generate(ctx, msgs, model.WithTools(infos), openai.WithResponseMessageModifier(func(ctx context.Context, m *schema.Message, raw []byte) (*schema.Message, error) {
		return readCost(ctx, m, raw, c.inputCost, c.outputCost)
	}))
	if err != nil {
		c.healthy.Store(false)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, runtime.ErrFormat):
			return nil, runtime.ErrFormat
		case errors.Is(err, runtime.ErrInvalid):
			return nil, runtime.ErrInvalid
		default:
			return nil, runtime.ErrTemporary
		}
	}
	c.healthy.Store(true)
	return out, nil
}

func readCost(ctx context.Context, m *schema.Message, raw []byte, inputCost, outputCost float64) (*schema.Message, error) {
	var envelope struct {
		Usage struct {
			Cost float64 `json:"cost"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return nil, runtime.ErrTemporary
	}
	cost := envelope.Usage.Cost
	in, out := runtime.Usage(m)
	if cost < 0 || in < 0 || out < 0 || m.ResponseMeta != nil && m.ResponseMeta.Usage != nil && m.ResponseMeta.Usage.TotalTokens < 0 {
		return nil, runtime.ErrInvalid
	}
	stage := metrics.Stage(ctx)
	metrics.RecordCost(stage, in, out, cost, inputCost, outputCost)
	if cost > 0 {
		audit.Cost(stage, in, out, cost, "provider")
		if m.Extra == nil {
			m.Extra = make(map[string]any)
		}
		m.Extra["usage.cost"] = cost
	}
	return m, nil
}

// subset operates on a per-request copy. Local validation still uses the
// unmodified 2020-12 schemas, including length and uniqueness constraints.
func subset(s *jsonschema.Schema) {
	s.Version = ""
	s.UniqueItems = false
	s.MinLength, s.MaxLength = nil, nil
	s.MinItems, s.MaxItems = nil, nil
	s.Minimum = ""
	if len(s.Enum) > 0 {
		s.Type = "string"
		for _, value := range s.Enum {
			if value == nil {
				s.Type = ""
				s.TypeEnhanced = []string{"string", "null"}
			}
		}
	}
	if s.Items != nil {
		subset(s.Items)
	}
	if s.Properties != nil {
		for p := s.Properties.Oldest(); p != nil; p = p.Next() {
			subset(p.Value)
		}
	}
}
