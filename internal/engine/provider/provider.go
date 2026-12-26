// Package provider adapts OpenAI-compatible Eino chat models to the runtime interface.
package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type model struct {
	plain *openai.ChatModel
	json  *openai.ChatModel
}

// New builds real models. An empty key is allowed only for explicit local providers.
// Tool-less calls request a JSON object; tool-calling calls keep the plain format.
func New(base, key, name string, timeout time.Duration) (*model, error) {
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
	httpClient := &http.Client{Timeout: timeout}
	var effort openai.ReasoningEffortLevel
	switch strings.ToLower(os.Getenv("LLM_REASONING_EFFORT")) {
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
