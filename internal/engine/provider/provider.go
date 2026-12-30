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
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type client struct {
	config                openai.ChatModelConfig
	timeout               time.Duration
	inputCost, outputCost float64
	healthy               atomic.Bool
	recorder              *llmlog.Recorder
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
// shared; messages, tool bindings and response formats are private to each
// call. journal, when non-nil, receives every actual HTTP attempt.
func NewConfigured(base, key, name string, timeout time.Duration, effortName string, inputPer1M, outputPer1M float64, journal ...llmlog.Sink) (runtime.ChatModel, error) {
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
	var rec *llmlog.Recorder
	if len(journal) > 0 && journal[0] != nil {
		rec = llmlog.NewRecorder(name, key, journal[0])
	}
	c := &client{inputCost: inputPer1M, outputCost: outputPer1M, recorder: rec, timeout: timeout, config: openai.ChatModelConfig{
		APIKey: key, BaseURL: strings.TrimRight(base, "/"), Model: name, ReasoningEffort: effort,
		HTTPClient: &http.Client{
			// The timeout is enforced as a deadline on the call context in
			// Generate, not by http.Client.Timeout: a transport-level timer
			// races the context check and closes the connection without
			// marking the context, which misclassifies the journal attempt.
			Transport:     transport{recorder: rec},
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

// JournalOf returns the journal recorder embedded in the model, or nil for
// models (and test doubles) without one. The engine passes it to the
// workflow so tool-call records share the same sink, model and secrets.
func JournalOf(m runtime.ChatModel) *llmlog.Recorder {
	if c, ok := m.(*client); ok {
		return c.recorder
	}
	return nil
}

func (c *client) Healthy() bool { return c.healthy.Load() }

// Bound responses before Eino deserializes them. Never pass an upstream error
// body, redirect Location or provider-authored error code to the workflow.
// The journal records every actual HTTP attempt with full bodies; credentials
// are redacted before a record leaves this process.
type transport struct {
	recorder *llmlog.Recorder
}

// capture reads the whole body and restores it byte-for-byte, so the journal
// sees the full text while the caller receives an undistorted stream.
func capture(body io.ReadCloser) (string, io.ReadCloser, error) {
	if body == nil {
		return "", body, nil
	}
	raw, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		return "", nil, err
	}
	text := string(raw)
	return text, io.NopCloser(strings.NewReader(text)), nil
}

// usageOf parses the token counts and the provider-reported cost straight
// from the response envelope, so the journal does not depend on later
// post-processing.
func usageOf(body string) (int, int, *float64) {
	var envelope struct {
		Usage struct {
			PromptTokens     int      `json:"prompt_tokens"`
			CompletionTokens int      `json:"completion_tokens"`
			Cost             *float64 `json:"cost"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return 0, 0, nil
	}
	return envelope.Usage.PromptTokens, envelope.Usage.CompletionTokens, envelope.Usage.Cost
}

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	stage := metrics.Stage(req.Context())
	task := metrics.Task(req.Context())
	recStage := stage + taskSuffix(task)
	// The request body is an [OI] chat completion envelope. It is read whole,
	// restored for the provider and kept replayable for internal retries.
	var reqBody string
	if req.Body != nil && req.Body != http.NoBody {
		text, restored, rerr := capture(req.Body)
		if rerr != nil {
			return nil, runtime.ErrTemporary
		}
		reqBody = text
		req.Body = restored
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(reqBody)), nil
		}
	}
	attempt := ""
	if t.recorder != nil {
		attempt = t.recorder.Begin(req.Context(), recStage, reqBody)
		// The stage loop links its tool-call records to exactly this HTTP
		// attempt through the holder installed in the call context.
		llmlog.NoteParent(req.Context(), attempt)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	finish := func(status string, httpStatus int, body, errMsg string) {
		if t.recorder == nil {
			return
		}
		tin, tout, cost := usageOf(body)
		t.recorder.Finish(req.Context(), attempt, recStage, status,
			httpStatus, body, errMsg, tin, tout, cost, start, reqBody)
	}
	if err != nil {
		metrics.Error("llm", "unavailable")
		// A caller's cancellation is not a timeout: only a deadline — ours
		// from Generate or a stage deadline — reaches the journal as one.
		status, reason := "error", "provider unreachable"
		if errors.Is(err, context.DeadlineExceeded) || req.Context().Err() == context.DeadlineExceeded {
			status, reason = "timeout", "deadline exceeded"
		} else if req.Context().Err() == context.Canceled {
			reason = "canceled"
		}
		finish(status, 0, "", reason)
		return nil, runtime.ErrTemporary
	}
	if resp.StatusCode == http.StatusOK {
		body, restored, cerr := capture(resp.Body)
		if cerr != nil {
			metrics.Error("llm", "unavailable")
			finish("error", resp.StatusCode, "", "response body unreadable")
			return nil, runtime.ErrTemporary
		}
		// The client receives the full body; the bound only guards against a
		// runaway stream, not against legitimate large completions.
		resp.Body = http.MaxBytesReader(nil, restored, 8<<20)
		finish("ok", resp.StatusCode, body, "")
		return resp, nil
	}
	defer resp.Body.Close()
	// Error bodies are recorded whole (they can exceed any small buffer);
	// format detection still scans only the head.
	body, _, berr := capture(resp.Body)
	if berr != nil {
		body = ""
	}
	head := body
	if len(head) > 8192 {
		head = head[:8192]
	}
	switch status := resp.StatusCode; {
	case status == 400 || status == 422:
		text := strings.ToLower(head)
		if strings.Contains(text, "response_format") || strings.Contains(text, "json_schema") ||
			strings.Contains(text, "json object") || strings.Contains(text, "json schema") {
			finish("error", status, body, "format rejected")
			return nil, runtime.ErrFormat
		}
	case status == 429:
		metrics.Error("llm", "rate_limit")
		finish("error", status, body, "rate limited")
		return nil, runtime.ErrTemporary
	case status == 408 || status == 409 || status >= 500:
		metrics.Error("llm", "gateway")
		finish("error", status, body, "gateway error")
		return nil, runtime.ErrTemporary
	case status == 401 || status == 403:
		metrics.Error("llm", "forbidden")
		finish("error", status, body, "credentials rejected")
		return nil, runtime.ErrInvalid
	}
	metrics.Error("llm", "invalid")
	finish("error", resp.StatusCode, body, "request rejected")
	return nil, runtime.ErrInvalid
}

// taskSuffix disambiguates sandbox traffic in the stage column without
// touching the pipeline stage names.
func taskSuffix(task string) string {
	if task == "sandbox" {
		return "/sandbox"
	}
	return ""
}

func (c *client) Generate(ctx context.Context, msgs []*schema.Message, infos []*schema.ToolInfo) (*schema.Message, error) {
	ctx = callbacks.InitCallbacks(ctx, nil)
	if c.timeout > 0 {
		// The transport-level deadline lives in the call context, so a
		// classification can tell the configured timeout and an external
		// cancellation apart by context.Err.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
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
