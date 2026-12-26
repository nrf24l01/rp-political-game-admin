// Package runtime executes one bounded model stage with explicit tools and schema checks.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/bundle"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

var ErrInvalid = errors.New("model_stage_invalid")
var ErrTemporary = errors.New("model_stage_temporary")
var ErrStale = errors.New("model_stage_stale")

// Tool is one of the six public read functions exposed to a stage.
type Tool struct {
	Name   string
	Schema json.RawMessage
	Call   func(context.Context, json.RawMessage) (json.RawMessage, error)
}

type Model interface {
	Generate(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.Message, error)
}

type limits struct {
	Iterations, Calls         int
	InputTokens, OutputTokens int
	Deadline                  time.Duration
}

var stageLimits = map[string]limits{
	"extract":    {Iterations: 1, Calls: 0, InputTokens: 6000, OutputTokens: 1800, Deadline: 60 * time.Second},
	"npc_plan":   {Iterations: 8, Calls: 6, InputTokens: 14000, OutputTokens: 1800, Deadline: 90 * time.Second},
	"npc_select": {Iterations: 1, Calls: 0, InputTokens: 4000, OutputTokens: 100, Deadline: 30 * time.Second},
	"npc_write":  {Iterations: 1, Calls: 0, InputTokens: 5000, OutputTokens: 700, Deadline: 45 * time.Second},
	"battle":     {Iterations: 12, Calls: 10, InputTokens: 28000, OutputTokens: 4500, Deadline: 180 * time.Second},
	"answer":     {Iterations: 7, Calls: 5, InputTokens: 10000, OutputTokens: 1200, Deadline: 60 * time.Second},
	"review":     {Iterations: 1, Calls: 0, InputTokens: 14000, OutputTokens: 1200, Deadline: 90 * time.Second},
}

// Run performs the whole stage: model, allowed tools, one semantic repair, strict JSON.
// It returns ErrInvalid for untrusted output and ErrTemporary for provider failures.
func Run(ctx context.Context, m Model, stage string, input any, tools []Tool, validate func(string, json.RawMessage) error) (json.RawMessage, error) {
	l, ok := stageLimits[stage]
	if !ok || validate == nil {
		return nil, ErrInvalid
	}
	if userDeadline := stageDeadline(); userDeadline > 0 {
		l.Deadline = userDeadline
	}
	runCtx, cancel := context.WithTimeout(ctx, l.Deadline)
	defer cancel()
	runCtx = metrics.WithStage(runCtx, stage)
	metrics.LLMStageDeadline.WithLabelValues(stage).Set(l.Deadline.Seconds())
	metrics.LLMInflight.WithLabelValues(stage).Inc()
	defer metrics.LLMInflight.WithLabelValues(stage).Dec()

	system, user, err := bundle.Render(stage, input)
	if err != nil {
		return nil, ErrInvalid
	}
	// The schema is fixed configuration, never user text. Providers that do not
	// enforce it natively still see the exact contract in the system message.
	system = stageSystem(system, stage)
	metrics.LLMContextBytes.WithLabelValues(stage).Observe(float64(len(system) + len(user)))
	msgs := []*schema.Message{schema.SystemMessage(system), schema.UserMessage(user)}
	infos := make([]*schema.ToolInfo, 0, len(tools))
	for _, t := range tools {
		info, err := bundle.ToolInfo(t.Name, t.Schema)
		if err != nil {
			return nil, ErrInvalid
		}
		infos = append(infos, info)
	}
	calls := 0
	exhausted := false
	seen := map[string]json.RawMessage{}
	for iter := 0; iter < l.Iterations; iter++ {
		start := time.Now()
		out, err := m.Generate(runCtx, msgs, infos)
		observeModel(runCtx, stage, start, out, err)
		if err != nil {
			return nil, ErrTemporary
		}
		if out == nil {
			return nil, ErrTemporary
		}
		if len(out.ToolCalls) > 0 {
			if len(infos) == 0 {
				return nil, ErrInvalid
			}
			msgs = append(msgs, out)
			for _, call := range out.ToolCalls {
				key := call.Function.Name + "\x00" + call.Function.Arguments
				if cached, ok := seen[key]; ok {
					metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "cached").Inc()
					audit.Tool(stage, call.Function.Name, "cached", len(call.Function.Arguments))
					msgs = append(msgs, schema.ToolMessage(string(cached), call.ID))
					continue
				}
				calls++
				if calls > l.Calls {
					metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "limit").Inc()
					audit.Tool(stage, call.Function.Name, "limit", len(call.Function.Arguments))
					exhausted = true
					msgs = append(msgs, schema.ToolMessage(`{"error":"limit"}`, call.ID))
					continue
				}
				tool := find(tools, call.Function.Name)
				if tool == nil {
					metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "forbidden").Inc()
					audit.Tool(stage, call.Function.Name, "forbidden", len(call.Function.Arguments))
					return nil, ErrInvalid
				}
				result, err := tool.Call(runCtx, json.RawMessage(call.Function.Arguments))
				if err != nil {
					switch {
					case errors.Is(err, ErrInvalid):
						metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "invalid_arguments").Inc()
						audit.Tool(stage, call.Function.Name, "invalid_arguments", len(call.Function.Arguments))
						result = []byte(`{"error":"invalid_arguments"}`)
					case errors.Is(err, ErrStale):
						metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "stale").Inc()
						audit.Tool(stage, call.Function.Name, "stale", len(call.Function.Arguments))
						return nil, ErrStale
					default:
						metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "error").Inc()
						audit.Tool(stage, call.Function.Name, "error", len(call.Function.Arguments))
						return nil, ErrTemporary
					}
				} else {
					metrics.LLMToolCalls.WithLabelValues(stage, call.Function.Name, "ok").Inc()
					audit.Tool(stage, call.Function.Name, "ok", len(call.Function.Arguments))
				}
				if len(result) > 256<<10 {
					return nil, ErrInvalid
				}
				seen[key] = result
				msgs = append(msgs, schema.ToolMessage(string(result), call.ID))
			}
			if exhausted {
				break
			}
			continue
		}
		return finalize(runCtx, m, stage, input, msgs, out.Content, validate)
	}
	// Iterations or tool budget are exhausted while the model still wanted tools.
	// Return one forced final JSON answer without new tool calls, using what was gathered.
	msgs = append(msgs, schema.UserMessage("Лимит инструментов исчерпан. Новые вызовы невозможны. Верни только итоговый JSON по выданной схеме, используя уже полученные данные."))
	start := time.Now()
	out, err := m.Generate(runCtx, msgs, nil)
	observeModel(runCtx, stage, start, out, err)
	if err != nil {
		return nil, ErrTemporary
	}
	if out == nil || len(out.ToolCalls) > 0 {
		return nil, ErrInvalid
	}
	return finalize(runCtx, m, stage, input, msgs, out.Content, validate)
}

func finalize(ctx context.Context, m Model, stage string, input any, msgs []*schema.Message, content string, validate func(string, json.RawMessage) error) (json.RawMessage, error) {
	body := []byte(trimJSON(content))
	verr := validate(stage, body)
	if verr == nil {
		return body, nil
	}
	issues := ""
	if verr != nil && verr.Error() != ErrInvalid.Error() {
		issues = verr.Error()
	}
	// One semantic repair. The bad candidate is explicitly untrusted.
	metrics.LLMRepairs.WithLabelValues(stage, "attempted").Inc()
	repair, err := bundle.RepairPacket(stage, input, content, issues)
	if err != nil {
		return nil, ErrInvalid
	}
	repair.System = stageSystem(repair.System, stage)
	repairMsgs := []*schema.Message{schema.SystemMessage(repair.System), schema.UserMessage(repair.User)}
	start := time.Now()
	fixed, err := m.Generate(ctx, repairMsgs, nil)
	observeModel(ctx, stage, start, fixed, err)
	if err != nil {
		metrics.LLMRepairs.WithLabelValues(stage, "error").Inc()
		return nil, ErrTemporary
	}
	if fixed == nil || len(fixed.ToolCalls) > 0 {
		metrics.LLMRepairs.WithLabelValues(stage, "failed").Inc()
		return nil, ErrInvalid
	}
	fixedBody := []byte(trimJSON(fixed.Content))
	if validate(stage, fixedBody) != nil {
		metrics.LLMRepairs.WithLabelValues(stage, "failed").Inc()
		return nil, ErrInvalid
	}
	metrics.LLMRepairs.WithLabelValues(stage, "ok").Inc()
	return fixedBody, nil
}

// RepairOnce re-asks the original stage with a previous candidate and explicit
// review issues. It allows exactly one correction and returns only validated JSON.
func RepairOnce(ctx context.Context, m Model, stage string, input any, previous, issues json.RawMessage, validate func(string, json.RawMessage) error) (json.RawMessage, error) {
	l, ok := stageLimits[stage]
	if !ok || validate == nil {
		return nil, ErrInvalid
	}
	if userDeadline := stageDeadline(); userDeadline > 0 {
		l.Deadline = userDeadline
	}
	runCtx, cancel := context.WithTimeout(ctx, l.Deadline)
	defer cancel()
	runCtx = metrics.WithStage(runCtx, stage)
	metrics.LLMStageDeadline.WithLabelValues(stage).Set(l.Deadline.Seconds())
	metrics.LLMInflight.WithLabelValues(stage).Inc()
	defer metrics.LLMInflight.WithLabelValues(stage).Dec()
	metrics.LLMRepairs.WithLabelValues(stage, "attempted").Inc()
	repair, err := bundle.RepairPacket(stage, input, string(previous), issues)
	if err != nil {
		return nil, ErrInvalid
	}
	repair.System = stageSystem(repair.System, stage)
	start := time.Now()
	out, err := m.Generate(runCtx, []*schema.Message{schema.SystemMessage(repair.System), schema.UserMessage(repair.User)}, nil)
	observeModel(runCtx, stage, start, out, err)
	if err != nil {
		metrics.LLMRepairs.WithLabelValues(stage, "error").Inc()
		return nil, ErrTemporary
	}
	if out == nil || len(out.ToolCalls) > 0 {
		metrics.LLMRepairs.WithLabelValues(stage, "failed").Inc()
		return nil, ErrInvalid
	}
	body := []byte(trimJSON(out.Content))
	if validate(stage, body) != nil {
		metrics.LLMRepairs.WithLabelValues(stage, "failed").Inc()
		return nil, ErrInvalid
	}
	metrics.LLMRepairs.WithLabelValues(stage, "ok").Inc()
	return body, nil
}

var stageRules = map[string]string{
	"extract":    "В effects subject и key — точные ID и предикаты, value строкой, quote — дословная подстрока source.text, at — YYYY-MM-DD не позже source.date или null. unresolved — массив точных дословных подстрок source.text, не пересказов. Значения ключей всегда латинскими токенами: place.control ∈ A|B|contested|unknown|<код страны> (только set; сторона должна быть названа рядом с объектом); place.defense ∈ none|guards|defended|unknown (только set; none только при прямом «охраны нет/без охраны/оставлен», не при «отведены силы/нет сведений/приказ»); unit.personnel — целое (unit people), unit.operational_aircraft — целое (unit vehicles); project.stage ∈ preparation|preparing|active|completed; project.promised_by — YYYY-MM-DD; agreement.status ∈ offered|active|ended|revoked|unknown (active только при явном подписании/ратификации); agreement.parties — коды стран через запятую (ES,PT); office.prime_minister — ID/имя персоны; asset.state ∈ operational|damaged|disabled|destroyed|unknown; country.policy — строка. Для места не используй status/state. end требует value, равный текущему value активного факта из context.facts; report не меняет состояние. add допустим только при известной числовой базе. Если занявший объект прямо не назван, ставь control=unknown или оставляй фразу в unresolved, не подставляй сторону.",
	"answer":     "Поля ответа: status, text, refs. В refs указывай только ID, полученные во входе или от инструментов.",
	"npc_plan":   "В options local_id — a/b/c, thread — стабильный ID открытой линии из state (например ES.ports), requires — точные subject/key/value из state, cause_ref — ID источника или null.",
	"npc_write":  "Поля text и refs. В refs только полученные ID. Сохраняй статус намерения, не превращай его в результат.",
	"battle":     "changes.region — точный ID региона из state/places (например R7); changes.before и after — коды контроля из state (A, B или государство), не словесные фразы; losses.pool — точный ID из pools, unit совпадает. Для outcome A/B/draw/partial нужны refs обеих сторон; при нехватке данных используй insufficient.",
	"review":     "issues[].code из схемы, path — путь к полю candidate, refs — опорные ID при наличии. Флагай только конкретные ошибки: устаревший факт, вымышленный ID/объект, подмена намерения уже совершённым событием вопреки evidence, неверная сторона, превышение потерь, противоречие goal/evidence. Не считай ошибками осторожные формулировки, caveats, пробелы и outcome=insufficient при нехватке данных: для insufficient достижения, потери и изменения могут быть пустыми или отсутствовать. В бою заявленные цели и действия A/B — допустимые входные данные арбитра; если A/B прямо описывает действие (наступает, занимает, остаётся), candidate вправе оценить его последствия при подтверждённом состоянии мира. Для npc_write поле evidence.goal — выбранный публичный вариант страны (action, thread, requires, refs): новое действие из goal.action допустимо как собственное решение/заявление страны, даже если его ещё нет в evidence; не требуй подтверждения его завершения. Проверяй только, что text не добавляет новые факты, имена, числа, повреждения или результаты сверх goal.action и evidence, не решает за другую сторону и не выдаёт намерение за завершённый результат. Если конкретных ошибок нет, верни issues=[].",
	"npc_select": "choice — только local_id из options или null, без текста.",
}

func stageSystem(system, stage string) string {
	if schemaJSON := domain.Schema(stage); len(schemaJSON) > 0 {
		system += "\n\nJSON Schema ответа:\n" + string(schemaJSON)
	}
	if rule := stageRules[stage]; rule != "" {
		system += "\n\nПравила полей:\n" + rule
	}
	return system
}

func trimJSON(v string) string {
	start, end := 0, len(v)
	for start < end && (v[start] == ' ' || v[start] == '\n' || v[start] == '\r' || v[start] == '\t') {
		start++
	}
	for end > start && (v[end-1] == ' ' || v[end-1] == '\n' || v[end-1] == '\r' || v[end-1] == '\t') {
		end--
	}
	return v[start:end]
}

func find(tools []Tool, name string) *Tool {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

func observeModel(ctx context.Context, stage string, start time.Time, out *schema.Message, err error) {
	elapsed := time.Since(start)
	metrics.LLMDuration.WithLabelValues(stage).Observe(elapsed.Seconds())
	jobID, attemptID := audit.JobIDs(ctx)
	if err != nil {
		metrics.LLMCalls.WithLabelValues(stage, "error").Inc()
		audit.Stage(stage, jobID, attemptID, "error", "provider", elapsed.Milliseconds(), 0, 0, 0, 0)
		return
	}
	metrics.LLMCalls.WithLabelValues(stage, "ok").Inc()
	var prompt, completion int
	if out != nil && out.ResponseMeta != nil && out.ResponseMeta.Usage != nil {
		u := out.ResponseMeta.Usage
		prompt, completion = u.PromptTokens, u.CompletionTokens
		metrics.LLMTokens.WithLabelValues(stage, "prompt").Add(float64(u.PromptTokens))
		metrics.LLMTokens.WithLabelValues(stage, "completion").Add(float64(u.CompletionTokens))
	}
	audit.Stage(stage, jobID, attemptID, "ok", "", elapsed.Milliseconds(), prompt, completion, 0, 0)
}

// Usage returns token counts for technical metrics only.
func Usage(msg *schema.Message) (int, int) {
	if msg == nil || msg.ResponseMeta == nil || msg.ResponseMeta.Usage == nil {
		return 0, 0
	}
	return msg.ResponseMeta.Usage.PromptTokens, msg.ResponseMeta.Usage.CompletionTokens
}

func stageDeadline() time.Duration {
	if v := os.Getenv("LLM_STAGE_DEADLINE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return 0
}
