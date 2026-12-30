-- +goose Up
-- Agent timeline linkage on the journal: one task (trace) groups the HTTP
-- attempts and tool calls of one job run; a tool call is its own attempt
-- linked to the HTTP attempt whose response contained it. Old rows keep
-- empty linkage. job.status and the extract message id are joined at read
-- time from job on trace_id, never stored here.
ALTER TABLE llm_call ADD COLUMN IF NOT EXISTS trace_id text NOT NULL DEFAULT '';
ALTER TABLE llm_call ADD COLUMN IF NOT EXISTS tool_call_id text NOT NULL DEFAULT '';
ALTER TABLE llm_call ADD COLUMN IF NOT EXISTS tool_name text NOT NULL DEFAULT '';
ALTER TABLE llm_call ADD COLUMN IF NOT EXISTS parent_attempt_id text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS llm_call_trace ON llm_call(trace_id, started_at DESC);
CREATE INDEX IF NOT EXISTS llm_call_parent ON llm_call(parent_attempt_id);
