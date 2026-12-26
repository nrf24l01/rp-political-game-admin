// Package bundle owns prompt versions. Model prompts live here, never in Telegram templates.
package bundle

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"text/template"

	"github.com/cloudwego/eino/schema"
	einoschema "github.com/eino-contrib/jsonschema"
)

//go:embed prompts/*.txt prompts/*.tmpl
var files embed.FS

var base = template.Must(template.New("base").Funcs(funcs).ParseFS(files, "prompts/base.system.txt", "prompts/input.user.tmpl", "prompts/repair.system.txt"))
var stages = map[string]*template.Template{}
var stageFiles = map[string]string{
	"extract": "prompts/extract.system.txt", "npc_plan": "prompts/npc_plan.system.txt",
	"npc_select": "prompts/npc_select.system.txt", "npc_write": "prompts/npc_write.system.txt",
	"battle": "prompts/battle.system.txt", "answer": "prompts/answer.system.txt", "review": "prompts/review.system.txt",
}

func init() {
	for stage, file := range stageFiles {
		text, err := files.ReadFile(file)
		if err != nil {
			panic(err)
		}
		stages[stage] = template.Must(template.New(stage).Funcs(funcs).Parse(string(text)))
	}
}

var funcs = template.FuncMap{"json": func(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}}

func baseText(name string) string {
	var b bytes.Buffer
	if err := base.ExecuteTemplate(&b, name, nil); err != nil {
		panic(err)
	}
	return b.String()
}

func render(t *template.Template, data any) (string, error) {
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

// Render returns fixed system instructions and one JSON user packet.
func Render(stage string, input any) (string, string, error) {
	st, ok := stages[stage]
	if !ok {
		return "", "", errors.New("unknown stage")
	}
	role, err := render(st, nil)
	if err != nil {
		return "", "", err
	}
	var inner bytes.Buffer
	tmpl, err := template.New("packet").Funcs(funcs).ParseFS(files, "prompts/input.user.tmpl")
	if err != nil {
		return "", "", err
	}
	if err := tmpl.ExecuteTemplate(&inner, "input.user.tmpl", map[string]any{"Input": input}); err != nil {
		return "", "", err
	}
	return baseText("base.system.txt") + "\n" + role, inner.String(), nil
}

type Repair struct{ System, User string }

// Repair keeps the original stage scope and adds one bounded correction instruction.
func RepairPacket(stage string, input any, previous string, issues any) (Repair, error) {
	st, ok := stages[stage]
	if !ok {
		return Repair{}, errors.New("unknown stage")
	}
	role, err := render(st, nil)
	if err != nil {
		return Repair{}, err
	}
	system := baseText("base.system.txt") + "\n" + role + "\n" + baseText("repair.system.txt")
	switch v := issues.(type) {
	case string:
		if v == "" {
			issues = "Предыдущий ответ не соответствует схеме или правилам задачи."
		}
	case json.RawMessage:
		if len(v) == 0 {
			issues = "Предыдущий ответ не соответствует схеме или правилам задачи."
		}
	}
	packet, err := json.Marshal(map[string]any{"input": input, "previous": previous, "issues": issues})
	if err != nil {
		return Repair{}, err
	}
	return Repair{System: system, User: string(packet)}, nil
}

var toolDescriptions = map[string]string{
	"read_state":    "Актуальные факты мира на дату запуска по subjects (ID или алиасы) и keys; пустые keys — все ключи. Возвращает items с value/status/since/refs.",
	"search_events": "Поиск по действующим публичным ревизиям: query, entities, cursor (из next или null). Возвращает sources с id/text/date и next.",
	"get_sources":   "Оригиналы уже выданных публичных источников по точным ID.",
	"read_plans":    "Открытые планы, обязательства и факты только активной NPC-страны (проекты, stage, promised_by, соглашения).",
	"read_battles":  "Опубликованные последствия прошлых боёв по parties и region; тактики соседних веток недоступны.",
	"read_map":      "Места эпохи из каталога по places: id, names, period, source, neighbors, facilities, плюс контроль/оборону.",
}

func ToolInfo(name string, raw json.RawMessage) (*schema.ToolInfo, error) {
	var s einoschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	desc := toolDescriptions[name]
	if desc == "" {
		desc = name
	}
	return &schema.ToolInfo{Name: name, Desc: desc, ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&s)}, nil
}
