// Package provider adapts OpenAI-compatible Eino chat models to the runtime interface.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type model struct {
	plain *openai.ChatModel
	json  *openai.ChatModel
}

// New builds real models. An empty key is allowed only for explicit local providers.
// Tool-less calls request a JSON object; tool-calling calls keep the plain format.
func New(base, key, name string, timeout time.Duration) (*model, error) {
	return NewConfigured(base, key, name, timeout, "")
}

// NewConfigured builds models with explicit reasoning effort from config.yml.
func NewConfigured(base, key, name string, timeout time.Duration, effortName string) (*model, error) {
	if name == "" {
		return nil, errors.New("missing_model")
	}
	host := base
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		host = u.Host
	}
	metrics.ModelInfo.Reset()
	metrics.ModelInfo.WithLabelValues(name, host).Set(1)
	if timeout <= 0 {
		timeout = 240 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout, Transport: &costTransport{base: http.DefaultTransport}}
	var effort openai.ReasoningEffortLevel
	switch strings.ToLower(effortName) {
	case "low":
		effort = openai.ReasoningEffortLevelLow
	case "high":
		effort = openai.ReasoningEffortLevelHigh
	case "medium":
		effort = openai.ReasoningEffortLevelMedium
	}
	plain, err := openai.NewChatModel(context.Background(), &openai.ChatModelConfig{
		APIKey: key, BaseURL: base, Model: name, Timeout: timeout, HTTPClient: httpClient, ReasoningEffort: effort,
	})
	if err != nil {
		return nil, err
	}
	structured, err := openai.NewChatModel(context.Background(), &openai.ChatModelConfig{
		APIKey: key, BaseURL: base, Model: name, Timeout: timeout, HTTPClient: httpClient, ReasoningEffort: effort,
		ResponseFormat: &openai.ChatCompletionResponseFormat{Type: openai.ChatCompletionResponseFormatTypeJSONObject},
	})
	if err != nil {
		return nil, err
	}
	return &model{plain: plain, json: structured}, nil
}

const maxCostBody = 64 << 20

// costTransport observes the provider response to record actual usage cost
// without changing the body returned to Eino.
type costTransport struct{ base http.RoundTripper }

type usageEnvelope struct {
	Usage struct {
		Cost             float64 `json:"cost"`
		PromptTokens     int     `json:"prompt_tokens"`
		CompletionTokens int     `json:"completion_tokens"`
	} `json:"usage"`
}

func (t *costTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		metrics.Error("llm", "unavailable")
		return resp, err
	}
	if resp == nil || req.Method != http.MethodPost || !strings.Contains(req.URL.Path, "/chat/completions") {
		return resp, nil
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		metrics.Error("llm", "rate_limit")
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		metrics.Error("llm", "forbidden")
	case resp.StatusCode >= 500:
		metrics.Error("llm", "gateway")
	case resp.StatusCode >= 400:
		metrics.Error("llm", "invalid")
	}
	if resp.StatusCode != http.StatusOK || resp.Body == nil {
		return resp, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCostBody+1))
	if err != nil {
		return resp, nil
	}
	if len(raw) > maxCostBody {
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), resp.Body))
		return resp, nil
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	var env usageEnvelope
	if json.Unmarshal(raw, &env) == nil {
		stage := metrics.Stage(req.Context())
		metrics.RecordCost(stage, env.Usage.PromptTokens, env.Usage.CompletionTokens, env.Usage.Cost)
		if env.Usage.Cost > 0 {
			audit.Cost(stage, env.Usage.PromptTokens, env.Usage.CompletionTokens, env.Usage.Cost, "provider")
		}
	}
	return resp, nil
}

func (m *model) Generate(ctx context.Context, msgs []*schema.Message, tools []*schema.ToolInfo) (*schema.Message, error) {
	call := func() (*schema.Message, error) {
		if len(tools) == 0 {
			return m.json.Generate(ctx, msgs)
		}
		withTools, err := m.plain.WithTools(tools)
		if err != nil {
			return nil, err
		}
		return withTools.Generate(ctx, msgs)
	}
	out, err := call()
	if err != nil && gatewayError(err) && ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(2 * time.Second):
		}
		out, err = call()
	}
	if err != nil {
		code := "provider"
		if ctx.Err() != nil {
			code = "timeout"
		} else if gatewayError(err) {
			code = "gateway"
		}
		metrics.Error("llm", code)
	}
	return out, err
}

// gatewayError retries only transient edge failures. Provider budget and durable
// retries remain owned by Game.
func gatewayError(err error) bool {
	s := err.Error()
	for _, code := range []string{"status code: 502", "status code: 503", "status code: 504"} {
		if strings.Contains(s, code) {
			return true
		}
	}
	return false
}
