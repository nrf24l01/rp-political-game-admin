// Sandbox subjects carry test-battle and tag-suggestion requests between the
// game and the engine as plain NATS request/reply. They never pass through
// JetStream: a private battle draft or a player tag must not be persisted by
// the broker or consumed by any other role.
package bus

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nats-io/nats.go"
)

// SandboxSubject receives test battle runs.
const SandboxSubject = "ai.v1.sandbox"

// SandboxTagsSubject receives tag→country mapping suggestions.
const SandboxTagsSubject = "ai.v1.sandbox.tags"

// SandboxBattleRequest wraps the same domain.Input JSON the regular battle
// job carries; the sandbox version is built from hand-entered briefs and
// never touches game storage.
type SandboxBattleRequest struct {
	Input json.RawMessage `json:"input"`
}

// SandboxBattleReply returns the private battle result JSON. Cost is reported
// only when the provider exposes it; otherwise it stays null.
type SandboxBattleReply struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Cost   *float64        `json:"cost,omitempty"`
}

// SandboxTagsRequest asks the model to propose country assignments for known
// Telegram tags. Only public group material is sent.
type SandboxTagsRequest struct {
	Countries []string        `json:"countries"`
	Authors   []SandboxAuthor `json:"authors"`
}

// SandboxAuthor is one candidate: tag, sample texts, post volume.
type SandboxAuthor struct {
	Tag   string   `json:"tag"`
	Texts []string `json:"texts"`
	Posts int      `json:"posts"`
}

// SandboxTagsReply maps a tag to a suggested country code and confidence.
type SandboxTagsReply struct {
	OK          bool                   `json:"ok"`
	Error       string                 `json:"error,omitempty"`
	Suggestions []SandboxTagSuggestion `json:"suggestions,omitempty"`
}

// RequestJSON performs a plain NATS request/reply with JSON payloads. The
// sandbox channel stays out of JetStream on purpose: private material never
// becomes a persisted broker message.
func (b *Bus) RequestJSON(ctx context.Context, subject string, in, out any, timeout time.Duration) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	msg, err := b.NC.RequestMsgWithContext(c, &nats.Msg{Subject: subject, Data: raw})
	if err != nil {
		return err
	}
	return json.Unmarshal(msg.Data, out)
}

// SandboxTagSuggestion is one proposed binding; the host confirms it manually
// before anything is stored.
type SandboxTagSuggestion struct {
	Tag        string  `json:"tag"`
	Country    string  `json:"country"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}

// LLMLogSubject carries the provider HTTP journal from the engine to the
// game. Closed channel: only the engine publishes, only the game consumes;
// the payloads contain redacted bodies and never credentials.
const LLMLogSubject = "ai.v1.llmlog"
