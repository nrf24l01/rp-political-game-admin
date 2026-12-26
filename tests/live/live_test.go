//go:build live

package live

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/config"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/bundle"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/provider"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

func providerFor(t *testing.T) (runtime.ChatModel, runtime.Config) {
	t.Helper()
	key := os.Getenv("LLM_API_KEY")
	if key == "" {
		t.Skip("LLM_API_KEY is required for live tests; model endpoint and deadlines are in config.yml")
	}
	path := os.Getenv("CONFIG_PATH")
	if path == "" {
		path = "../../config.yml"
	}
	cfg, err := config.LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	metrics.SetCostTariffs(cfg.LLM.CostInputPer1M, cfg.LLM.CostOutputPer1M)
	deadlines := make(map[string]time.Duration, len(cfg.LLM.StageDeadlines))
	for stage, d := range cfg.LLM.StageDeadlines {
		deadlines[stage] = d.Std()
	}
	limits, err := runtime.DefaultConfig().WithDeadlines(deadlines)
	if err != nil {
		t.Fatal(err)
	}
	m, err := provider.NewConfigured(cfg.LLM.BaseURL, key, cfg.LLM.Model, cfg.LLM.Timeout.Std(), cfg.LLM.ReasoningEffort, cfg.LLM.CostInputPer1M, cfg.LLM.CostOutputPer1M)
	if err != nil {
		t.Fatal(err)
	}
	return m, limits
}

// dispatch adapts the fixture tool set to the stage dispatcher, which owns
// normalization, validation, caching and the per-stage allowlist.
func dispatch(tools []runtime.Tool) runtime.Tools {
	byName := make(map[string]runtime.Tool, len(tools))
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	return func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		tool, ok := byName[name]
		if !ok || tool.Call == nil {
			return nil, runtime.ErrInvalid
		}
		return tool.Call(ctx, args)
	}
}

func readFixture(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func evidenceList(v map[string]any) []string {
	var ids []string
	list, _ := v["evidence"].([]any)
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func stageTools(includePlans bool, fixture map[string]any) []runtime.Tool {
	names := []string{"read_state", "search_events", "get_sources", "read_battles", "read_map"}
	if includePlans {
		names = append(names, "read_plans")
	}
	evidence := fixture["evidence"]
	state := fixture["state"]
	return toolsFrom(names, evidence, state)
}

func toolsFrom(names []string, evidence, state any) []runtime.Tool {
	var out []runtime.Tool
	for _, name := range names {
		n := name
		out = append(out, runtime.Tool{Name: n, Schema: domain.Schema("tool_" + n), Call: func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
			norm, err := domain.NormalizeToolArgs(n, args)
			if err != nil || domain.Validate("tool_"+n, norm) != nil {
				return nil, runtime.ErrInvalid
			}
			switch n {
			case "read_state":
				b, _ := json.Marshal(map[string]any{"snapshot": 1, "items": state, "next": nil})
				return b, nil
			case "search_events", "get_sources", "read_battles":
				b, _ := json.Marshal(map[string]any{"sources": evidence, "next": nil})
				return b, nil
			case "read_plans":
				return []byte(`{"state":[],"next":null}`), nil
			case "read_map":
				b, _ := json.Marshal(map[string]any{"places": []map[string]any{{"id": "R7", "names": []string{"R7"}, "source": "fixture", "from": "1930-01-01", "until": "1945-12-31"}}, "next": nil})
				return b, nil
			}
			return []byte(`{}`), nil
		}})
	}
	return out
}

func TestProviderToolCalling(t *testing.T) {
	m, _ := providerFor(t)
	info, err := bundle.ToolInfo("read_state", domain.Schema("tool_read_state"))
	if err != nil {
		t.Fatal(err)
	}
	tools := []*schema.ToolInfo{info}
	msgs := []*schema.Message{
		schema.SystemMessage("Ты проверяешь состояние мира. Перед ответом обязательно вызови инструмент read_state для субъекта R7."),
		schema.UserMessage("Какое состояние обороны у R7?"),
	}
	out, err := m.Generate(t.Context(), msgs, tools)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("tool_calls=%d content=%s", len(out.ToolCalls), out.Content)
	if len(out.ToolCalls) == 0 {
		t.Fatalf("model did not request a tool call: %s", out.Content)
	}
	if out.ToolCalls[0].Function.Name != "read_state" {
		t.Fatalf("unexpected tool %q", out.ToolCalls[0].Function.Name)
	}
	t.Logf("args=%s", out.ToolCalls[0].Function.Arguments)
}

type tracedModel struct {
	inner runtime.ChatModel
	t     *testing.T
}

func (m *tracedModel) Generate(ctx context.Context, msgs []*schema.Message, tools []*schema.ToolInfo) (*schema.Message, error) {
	out, err := m.inner.Generate(ctx, msgs, tools)
	if err != nil {
		m.t.Logf("MODEL ERROR: %T %q", err, err.Error())
		return out, err
	}
	if out != nil {
		names := make([]string, 0, len(out.ToolCalls))
		for _, c := range out.ToolCalls {
			names = append(names, c.Function.Name+"("+c.Function.Arguments+")")
		}
		m.t.Logf("MODEL OUT tools=%v content=%s", names, truncate(out.Content, 1200))
	}
	return out, err
}

func TestStages(t *testing.T) {
	inner, cfg := providerFor(t)
	m := &tracedModel{inner: inner, t: t}
	for _, name := range []string{"extract", "answer", "npc_plan", "npc_select", "npc_write", "review", "battle"} {
		t.Run(name, func(t *testing.T) {
			in := readFixture(t, name+".input")
			out := readFixture(t, name+".output")
			if name == "review" {
				writeIn := readFixture(t, "npc_write.input")
				if ev, ok := in["evidence"].(map[string]any); ok {
					ev["goal"] = writeIn["option"]
				}
			}
			_ = out
			var tools []runtime.Tool
			switch name {
			case "npc_plan":
				tools = stageTools(true, in)
			case "answer", "battle":
				tools = stageTools(false, in)
			}
			var validate func(json.RawMessage) error
			switch name {
			case "extract":
				srcMap := in["source"].(map[string]any)
				src := domain.Source{ID: srcMap["id"].(string), Text: srcMap["text"].(string), Date: "1936-06-02"}
				entities := map[string][]string{"R7": {"R7"}}
				validate = func(raw json.RawMessage) error {
					if domain.Validate("extract", raw) != nil {
						return runtime.ErrInvalid
					}
					var x domain.Extraction
					if json.Unmarshal(raw, &x) != nil || domain.ValidateExtraction(src, x, nil, entities) != nil {
						return runtime.ErrInvalid
					}
					return nil
				}
			case "answer":
				allowed := domain.Allowed{}
				for _, id := range evidenceList(in) {
					allowed[id] = true
				}
				validate = func(raw json.RawMessage) error {
					if _, err := domain.CheckAnswer(raw, allowed); err != nil {
						return runtime.ErrInvalid
					}
					return nil
				}
			case "npc_plan":
				state := in["state"].([]any)
				allowed := domain.Allowed{}
				for _, id := range evidenceList(in) {
					allowed[id] = true
				}
				for _, item := range state {
					m := item.(map[string]any)
					if ref, ok := m["ref"].(string); ok {
						allowed[ref] = true
					}
				}
				validate = func(raw json.RawMessage) error {
					if domain.Validate("npc_plan", raw) != nil {
						return runtime.ErrInvalid
					}
					var plan struct {
						Options []struct {
							LocalID  string   `json:"local_id"`
							Kind     string   `json:"kind"`
							Action   string   `json:"action"`
							Refs     []string `json:"refs"`
							Thread   string   `json:"thread"`
							CauseRef *string  `json:"cause_ref"`
							Requires []struct {
								Subject string `json:"subject"`
								Key     string `json:"key"`
								Value   string `json:"value"`
							} `json:"requires"`
						} `json:"options"`
					}
					if json.Unmarshal(raw, &plan) != nil {
						return runtime.ErrInvalid
					}
					for _, o := range plan.Options {
						if len(o.Refs) == 0 || !allowed.Check(o.Refs) || o.Thread == "" || o.Action == "" {
							return runtime.ErrInvalid
						}
						if o.Kind == "pivot" && (o.CauseRef == nil || *o.CauseRef == "" || !allowed[*o.CauseRef]) {
							return runtime.ErrInvalid
						}
						if o.CauseRef != nil && *o.CauseRef != "" && !allowed[*o.CauseRef] {
							return runtime.ErrInvalid
						}
						for _, req := range o.Requires {
							found := false
							for _, item := range state {
								m := item.(map[string]any)
								if m["subject"] == req.Subject && m["key"] == req.Key && m["value"] == req.Value {
									found = true
								}
							}
							if !found {
								return runtime.ErrInvalid
							}
						}
					}
					return nil
				}
			case "npc_select":
				validate = func(raw json.RawMessage) error {
					if domain.Validate("npc_select", raw) != nil {
						return runtime.ErrInvalid
					}
					var sel struct {
						Choice *string `json:"choice"`
					}
					if json.Unmarshal(raw, &sel) != nil {
						return runtime.ErrInvalid
					}
					if sel.Choice != nil && *sel.Choice != "a" {
						return runtime.ErrInvalid
					}
					return nil
				}
			case "npc_write":
				allowed := domain.Allowed{}
				for _, id := range evidenceList(in) {
					allowed[id] = true
				}
				validate = func(raw json.RawMessage) error {
					if domain.Validate("npc_write", raw) != nil {
						return runtime.ErrInvalid
					}
					var w struct {
						Text string   `json:"text"`
						Refs []string `json:"refs"`
					}
					if json.Unmarshal(raw, &w) != nil || !allowed.Check(w.Refs) || len(w.Refs) == 0 {
						return runtime.ErrInvalid
					}
					return nil
				}
			case "review":
				validate = func(raw json.RawMessage) error {
					if domain.Validate("review", raw) != nil {
						return runtime.ErrInvalid
					}
					return nil
				}
			case "battle":
				allowed := domain.Allowed{}
				for _, id := range evidenceList(in) {
					allowed[id] = true
				}
				for _, side := range []string{"A", "B"} {
					if m, ok := in[side].(map[string]any); ok {
						allowed[m["id"].(string)] = true
					}
				}
				pools := []domain.Pool{{ID: "A1", Side: "A", Unit: "people", Max: intPtr(200)}, {ID: "B1", Side: "B", Unit: "people", Max: intPtr(100)}}
				validate = func(raw json.RawMessage) error {
					if domain.Validate("battle", raw) != nil {
						return runtime.ErrInvalid
					}
					if _, err := domain.CheckBattle(raw, pools, allowed, nil, map[string]string{"R7": "B"}); err != nil {
						return runtime.ErrInvalid
					}
					return nil
				}
			}
			start := time.Now()
			got, err := runtime.Run(t.Context(), runtime.FromChat(m), cfg, name, in, dispatch(tools), validate)
			if err != nil {
				t.Fatalf("%s failed after %s: %v", name, time.Since(start), err)
			}
			t.Logf("%s ok in %s: %s", name, time.Since(start), truncate(string(got), 500))
			if name == "npc_select" && !strings.Contains(string(got), `"a"`) {
				t.Fatalf("npc_select chose unavailable option: %s", got)
			}
		})
	}
}

func intPtr(v int) *int { return &v }
func truncate(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}
