// Package provider adapts an OpenAI-compatible Eino chat model to the runtime interface.
package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/schema"
)

type model struct {
	inner *openai.ChatModel
}

// New builds a real model. An empty key is allowed only for explicit local providers.
func New(base, key, name string, timeout time.Duration) (*model, error) {
	if name == "" {
		return nil, errors.New("missing_model")
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	cfg := &openai.ChatModelConfig{
		APIKey: key, BaseURL: base, Model: name,
		Timeout: timeout, HTTPClient: &http.Client{Timeout: timeout},
	}
	cm, err := openai.NewChatModel(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	return &model{inner: cm}, nil
}

func (m *model) Generate(ctx context.Context, msgs []*schema.Message, tools []*schema.ToolInfo) (*schema.Message, error) {
	if len(tools) == 0 {
		return m.inner.Generate(ctx, msgs)
	}
	withTools, err := m.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return withTools.Generate(ctx, msgs)
}
