// Package workflows: sandbox handlers. They serve direct NATS requests from
// the web admin UI: an isolated test battle and tag→country suggestions.
// Nothing here touches JetStream, game storage or Telegram delivery.
package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nats-io/nats.go"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
)

const sandboxTimeout = 15 * time.Minute

// SubscribeBattle registers the test-battle request subject on the worker
// connection. The subscription lives as long as the JetStream consumers.
func (s *Service) SubscribeBattle() (*nats.Subscription, error) {
	sub, err := s.Bus.NC.Subscribe(bus.SandboxSubject, func(m *nats.Msg) {
		s.serveBattle(m)
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// SubscribeTags registers the tag-suggestion request subject.
func (s *Service) SubscribeTags() (*nats.Subscription, error) {
	sub, err := s.Bus.NC.Subscribe(bus.SandboxTagsSubject, func(m *nats.Msg) {
		s.serveTags(m)
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

func (s *Service) serveBattle(m *nats.Msg) {
	ctx, cancel := context.WithTimeout(context.Background(), sandboxTimeout)
	defer cancel()
	out := new(bus.SandboxBattleReply)
	var req bus.SandboxBattleRequest
	if json.Unmarshal(m.Data, &req) != nil {
		out.Error = "invalid_request"
		replyJSON(m, out)
		return
	}
	_, result, err := s.sandboxBattle(ctx, req.Input)
	if err != nil {
		out.Error = classify(err).Error()
	} else {
		out.OK, out.Result = true, result
	}
	replyJSON(m, out)
}

// sandboxBattle serves one sandbox battle on the real request path: a
// per-request copy of the service marked as sandbox. The sandbox grant is
// empty by construction, so no stage may run with tools, and no validator
// is weakened.
func (s *Service) sandboxBattle(ctx context.Context, input json.RawMessage) (*pb.PublicResult, []byte, error) {
	svc := *s
	svc.sandbox = true
	return svc.Workflow(ctx, bus.Battle, &pb.ContextReply{Scope: &pb.Scope{}, InputJson: input})
}

func (s *Service) serveTags(m *nats.Msg) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out := new(bus.SandboxTagsReply)
	var req bus.SandboxTagsRequest
	if json.Unmarshal(m.Data, &req) != nil || len(req.Authors) == 0 {
		out.Error = "invalid_request"
		replyJSON(m, out)
		return
	}
	out.OK = true
	out.Suggestions = s.suggestTags(ctx, req)
	replyJSON(m, out)
}

func replyJSON(m *nats.Msg, out any) {
	raw, err := json.Marshal(out)
	if err != nil {
		raw = []byte(`{"ok":false,"error":"encode_failed"}`)
	}
	_ = m.Respond(raw)
}

// suggestTags runs one direct model call. The model only proposes; the host
// confirms or corrects every binding in the UI before it is stored.
func (s *Service) suggestTags(ctx context.Context, req bus.SandboxTagsRequest) []bus.SandboxTagSuggestion {
	if s.Model == nil {
		return nil
	}
	authors := make([]map[string]any, 0, len(req.Authors))
	for _, a := range req.Authors {
		authors = append(authors, map[string]any{"tag": a.Tag, "texts": a.Texts, "posts": a.Posts})
	}
	data, err := json.Marshal(map[string]any{"countries": req.Countries, "authors": authors})
	if err != nil {
		return nil
	}
	system := "Ты предлагаешь привязку Telegram-тегов игроков к странам политической игры. " +
		"Учитывай только публичный материал: тексты сообщений, их количество, упоминания стран. " +
		"Должность или никнейм — не страна. Ответ — только JSON без пояснений."
	var user string
	if len(req.Countries) == 1 && req.Countries[0] == "__propose__" {
		user = "Определи, какую страну представляет автор по текстам. Страны можно называть " +
			"по названию (например \"Германский рейх\", \"Османская империя\"), не ограничен готовым списком.\n" +
			"Кандидаты:\n" + string(data) + "\n" +
			"Верни JSON {\"suggestions\":[{\"tag\":\"@x\",\"country\":\"Название страны\",\"confidence\":0.8,\"reason\":\"кратко\"}]}. " +
			"Если тексты не указывают на страну или это должность/никнейм — верни country=\"\"."
	} else {
		user = "Список стран (двухбуквенные коды): " + fmt.Sprint(req.Countries) + "\n" +
			"Кандидаты:\n" + string(data) + "\n" +
			"Верни JSON {\"suggestions\":[{\"tag\":\"@x\",\"country\":\"XX\",\"confidence\":0.8,\"reason\":\"кратко\"}]}. " +
			"Для тегов без уверенного соответствия верни country=\"\"."
	}
	msgs := []*schema.Message{schema.SystemMessage(system), schema.UserMessage(user)}
	out, err := s.Model.Generate(ctx, msgs, nil)
	if err != nil {
		return nil
	}
	var parsed struct {
		Suggestions []bus.SandboxTagSuggestion `json:"suggestions"`
	}
	text := contentText(out)
	if json.Unmarshal([]byte(text), &parsed) != nil {
		if err := json.Unmarshal([]byte(extractJSON(text)), &parsed); err != nil {
			return nil
		}
	}
	// Propose mode (sentinel "__propose__"): the model may name a country
	// outside the catalog, returning its NAME in country. The host confirms
	// manually, so no rights are granted. Catalog mode keeps the strict
	// restriction to the offered codes.
	propose := len(req.Countries) == 1 && req.Countries[0] == "__propose__"
	clean := make([]bus.SandboxTagSuggestion, 0, len(parsed.Suggestions))
	for _, s := range parsed.Suggestions {
		if propose {
			if strings.TrimSpace(s.Country) != "" {
				clean = append(clean, s)
			}
			continue
		}
		if slices.Contains(req.Countries, s.Country) {
			clean = append(clean, s)
		}
	}
	return clean
}

func contentText(m *schema.Message) string {
	if m == nil {
		return ""
	}
	out := ""
	if m.Content != "" {
		out += m.Content
	}
	for _, part := range m.MultiContent {
		out += string(part.Text)
	}
	return out
}

func extractJSON(s string) string {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}
