// Package audit writes structured, privacy-bounded operational events.
//
// Every state-changing operation logs stable identifiers (message_id, job_id,
// event_id, attempt_id, country, cycle, revisions) and metadata such as text
// lengths and counts, so an incident can be reconstructed by joining these IDs
// with PostgreSQL. Post bodies, fact texts, effect summaries, secret bodies,
// private notes, battle tactics and drafts are never written: only their IDs
// and metadata are logged. No credentials, tokens or raw SQL errors.
package audit

import (
	"context"
	"log/slog"
)

type jobKey struct{}

type jobInfo struct{ jobID, attemptID string }

// WithJob carries opaque job identifiers for stage logs.
func WithJob(ctx context.Context, jobID, attemptID string) context.Context {
	return context.WithValue(ctx, jobKey{}, jobInfo{jobID, attemptID})
}

// JobIDs returns opaque job identifiers or empty strings.
func JobIDs(ctx context.Context) (string, string) {
	if v, ok := ctx.Value(jobKey{}).(jobInfo); ok {
		return v.jobID, v.attemptID
	}
	return "", ""
}

func attrs(kv ...any) []any { return kv }

// Update records the routing decision for one Telegram update.
func Update(updateID, chat, thread, user, msgID int64, kind, command, outcome string) {
	slog.Info("tg_update",
		"update_id", updateID, "chat_id", chat, "thread_id", thread,
		"user_id", user, "msg_id", msgID, "kind", kind,
		"command", command, "outcome", outcome)
}

// PublicPost records a stored public revision: identifiers and body length
// only. The full body is persisted in pub_revision and stays out of logs.
func PublicPost(msgID int64, rev int64, seq int64, origin, author, day, event string, bodyLen int, updateID int64) {
	slog.Info("pub_revision",
		"msg_id", msgID, "rev", rev, "seq", seq, "origin", origin,
		"author_id", author, "game_day", day, "event", event,
		"update_id", updateID, "body_chars", bodyLen)
}

// Buffer records a message held before its battle thread is registered.
func Buffer(thread, msgID, author int64, event string, updateID int64, length int) {
	slog.Info("thread_buffer", "thread_id", thread, "msg_id", msgID,
		"author_id", author, "event", event, "update_id", updateID, "chars", length)
}

// Job records a job lifecycle transition.
func Job(jobID, kind, status, code, attempt, inputID string, generation, failures int, snapshot, access, config, inputRev uint64) {
	slog.Info("job_state",
		"job_id", jobID, "kind", kind, "status", status, "code", code,
		"attempt_id", attempt, "input_id", inputID, "generation", generation,
		"failures", failures, "snapshot", snapshot, "access_revision", access,
		"config_revision", config, "input_revision", inputRev)
}

// Outbox records publication of a job message to JetStream.
func Outbox(eventID, jobID, subject, kind, result string, attempts int) {
	slog.Info("outbox_publish", "event_id", eventID, "job_id", jobID,
		"subject", subject, "kind", kind, "result", result, "attempts", attempts)
}

// Extraction records the accepted effects for one public revision: counts
// only, without effect details or summary text.
func Extraction(msgID int64, rev int64, generation int64, effects int, unresolved int) {
	slog.Info("extraction_applied", "msg_id", msgID, "rev", rev,
		"generation", generation, "effects", effects, "unresolved", unresolved)
}

// Rebuild records the start of a projection rebuild.
func Rebuild(generation int64, head int64, sources int, reason string) {
	slog.Info("projection_rebuild", "generation", generation, "head", head,
		"sources", sources, "reason", reason)
}

// Battle records a battle lifecycle event without tactics.
func Battle(no, round, thread int64, event, status, partyA, partyB string, inputs int) {
	slog.Info("battle_event", "battle_no", no, "round", round, "thread_id", thread,
		"event", event, "status", status, "party_a", partyA, "party_b", partyB,
		"inputs", inputs)
}

// BattleInput records one frozen input revision. Body stays out of logs.
func BattleInput(thread, round, msgID, rev, author int64, side string, edited bool) {
	slog.Info("battle_input", "thread_id", thread, "round", round, "msg_id", msgID,
		"rev", rev, "author_id", author, "side", side, "edited", edited)
}

// Secret records a restricted note creation/change without its body.
func Secret(id string, rev int, event string, countries []string, audience int, startDay, endDay string, arbiter bool) {
	slog.Info("restricted_note", "note_id", id, "rev", rev, "event", event,
		"countries", countries, "audience_count", audience,
		"start_day", startDay, "end_day", endDay, "arbiter", arbiter)
}

// Delivery records the external Telegram effect by job and part IDs only.
func Delivery(jobID, mode, status string, parts int, tgIDs []int64) {
	slog.Info("delivery", "job_id", jobID, "mode", mode, "status", status,
		"parts", parts, "tg_msg_ids", tgIDs)
}

// NPC records NPC slot lifecycle without post text.
func NPC(day string, cycle int, country, status, jobID string, generation int, code string) {
	slog.Info("npc_slot", "local_day", day, "cycle", cycle, "country", country,
		"status", status, "job_id", jobID, "generation", generation, "code", code)
}

// Stage records one model stage attempt with technical metrics only.
func Stage(stage, jobID, attemptID, result, code string, durationMS int64, promptTokens, completionTokens int, cost float64, tools int) {
	slog.Info("llm_stage", "stage", stage, "job_id", jobID,
		"attempt_id", attemptID, "result", result, "code", code,
		"duration_ms", durationMS, "prompt_tokens", promptTokens,
		"completion_tokens", completionTokens, "cost_usd", cost, "tools", tools)
}

// Cost records one provider or tariff cost observation without raw usage text.
func Cost(stage string, promptTokens, completionTokens int, cost float64, source string) {
	slog.Info("llm_cost", "stage", stage, "prompt_tokens", promptTokens,
		"completion_tokens", completionTokens, "cost_usd", cost, "source", source)
}

// Tool records a model tool request without its arguments.
func Tool(stage, tool, result string, argsBytes int) {
	slog.Info("llm_tool", "stage", stage, "tool", tool, "result", result,
		"args_bytes", argsBytes)
}

// Command records an administrative or participant command outcome.
func Command(updateID, chat, thread, user, msgID int64, command, result string, args map[string]any) {
	kv := attrs("update_id", updateID, "chat_id", chat, "thread_id", thread,
		"user_id", user, "msg_id", msgID, "command", command, "result", result)
	for k, v := range args {
		kv = append(kv, k, v)
	}
	slog.Info("command", kv...)
}

// CountryRelease records a host freeing a country from its player.
func CountryRelease(code string, former int64) {
	slog.Info("country_release", "country", code, "former_player", former)
}
