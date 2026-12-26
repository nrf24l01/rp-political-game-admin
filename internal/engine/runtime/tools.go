package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Tool is one public read capability. Name and schema come from the registry.
type Tool struct {
	Name   string
	Schema json.RawMessage
	Call   func(context.Context, json.RawMessage) (json.RawMessage, error)
}

// A registry lives only for one stage, which executes tool calls serially.
type registry struct {
	stage    string
	dispatch Tools
	left     int
	seen     map[string]json.RawMessage
	pages    []json.RawMessage
}

func (r *registry) allowed() []Tool {
	if r.dispatch == nil || r.left == 0 {
		return nil
	}
	names := []string{"read_state", "search_events", "get_sources", "read_battles", "read_map"}
	if r.stage == "npc_plan" {
		names = append(names, "read_plans")
	}
	list := make([]Tool, 0, len(names))
	for _, name := range names {
		list = append(list, Tool{Name: name, Schema: domain.Schema("tool_" + name),
			Call: func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
				return r.read(ctx, name, args)
			}})
	}
	return list
}

func (r *registry) read(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	status := "error"
	defer func() {
		metrics.LLMToolCalls.WithLabelValues(r.stage, name, status).Inc()
		audit.Tool(r.stage, name, status, len(args))
	}()
	if r.left == 0 {
		status = "limit"
		return json.RawMessage(`{"error":"limit"}`), nil
	}
	r.left--
	if len(args) > 8192 || !safeObject(args, "tool") {
		status = "invalid_arguments"
		return json.RawMessage(`{"error":"invalid_arguments"}`), nil
	}
	norm, err := domain.NormalizeToolArgs(name, args)
	if err != nil || domain.Validate("tool_"+name, norm) != nil {
		status = "invalid_arguments"
		return json.RawMessage(`{"error":"invalid_arguments"}`), nil
	}
	// All registered arguments are strings, string lists, or null. Re-encoding
	// normalizes escaped strings, whitespace and property order.
	var fields map[string]any
	if json.Unmarshal(norm, &fields) != nil {
		return nil, ErrInvalid
	}
	canonical, err := json.Marshal(fields)
	if err != nil {
		return nil, ErrInvalid
	}
	key := name + "\x00" + string(canonical)
	if cached, ok := r.seen[key]; ok {
		status = "cached"
		return cached, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	page, err := r.dispatch(readCtx, name, canonical)
	switch {
	case errors.Is(err, ErrStale):
		status = "stale"
		return nil, ErrStale
	case readCtx.Err() != nil || errors.Is(err, ErrTemporary):
		return nil, ErrTemporary
	case err != nil:
		status = "not_available"
		page = json.RawMessage(`{"error":"not_available"}`)
	case len(page) > 256<<10 || !safeObject(page, "tool"):
		return nil, ErrInvalid
	default:
		status = "ok"
		r.pages = append(r.pages, page)
	}
	r.seen[key] = page
	return page, nil
}

// Check field names, never the contents of source text or opaque cursors.
// This also rejects duplicate keys before optional nulls are normalized.
func safeObject(raw []byte, stage string) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) || !json.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return safeValue(dec, stage, "", 0)
}

func safeValue(d *json.Decoder, stage, field string, depth int) bool {
	tok, err := d.Token()
	if err != nil || depth > 24 {
		return false
	}
	if depth <= 2 {
		switch field {
		case "date", "game_day", "cutoff":
			s, ok := tok.(string)
			if _, err := time.Parse(time.DateOnly, s); !ok || err != nil {
				return false
			}
		case "bundle_version":
			if tok != "1936.v1" {
				return false
			}
		}
	}
	if tok != json.Delim('{') && tok != json.Delim('[') {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		key := ""
		if tok == json.Delim('{') {
			k, err := d.Token()
			name, ok := k.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
			key = strings.ToLower(name)
			switch strings.ReplaceAll(key, "_", "") {
			case "grant", "jobid", "attemptid", "scope", "chatid", "telegramid", "token", "apikey",
				"authorization", "recipient", "deliveryaddress", "replytomessage", "bottoken",
				"userid", "telegramuserid", "messagethreadid", "accesstoken":
				return false
			case "restricted", "secrets", "secret", "overrides", "tactics":
				if stage != "battle" && stage != "npc_select" {
					return false
				}
			}
		}
		if !safeValue(d, stage, key, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}
