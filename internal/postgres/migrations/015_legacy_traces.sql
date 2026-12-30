-- +goose Up
-- One-shot backfill of trace_id for legacy tool-call chains journaled before
-- the trace id existed (the column itself is introduced by 013). Old attempts
-- were written per HTTP round trip, so a tool round is split into a root call
-- (request = exactly system+user, response carrying the model's tool_calls)
-- and continuation calls whose request repeats the same system+user prefix,
-- repeats the root's first tool_call id on the assistant message at index 2
-- and contains the matching role=tool answer in the history.
--
-- Rules, in the interest of never guessing:
--   * only finished (status='ok') rows with an empty trace_id;
--   * only whole, valid JSON bodies (oversized part-carried bodies and
--     unparseable junk are skipped via request/response_parts and
--     pg_input_is_valid, so the cast below can never fail);
--   * a root without a continuation and single unpaired rows stay untouched;
--   * rows that already carry a trace_id are never rewritten;
--   * a tool_call id that links to more than one root is ambiguous: the whole
--     chain is skipped rather than guessed by time or names.
--
-- The linked set (root + every matching continuation) receives
-- trace_id = root.attempt_id::text. Bodies are never modified. Repeating the
-- migration is a no-op because freshly stamped rows no longer have an empty
-- trace_id.

WITH cand AS (
  SELECT attempt_id,
         request_body::jsonb AS req,
         response_body::jsonb AS resp
  FROM llm_call
  WHERE coalesce(trace_id, '') = ''
    AND status = 'ok'
    AND request_parts = 0
    AND response_parts = 0
    AND pg_input_is_valid(request_body, 'jsonb')
    AND pg_input_is_valid(response_body, 'jsonb')
),
root AS (
  SELECT attempt_id,
         req->'messages'->0 AS msg0,
         req->'messages'->1 AS msg1,
         resp #>> '{choices,0,message,tool_calls,0,id}' AS tool_id
  FROM cand
  WHERE jsonb_typeof(req->'messages') = 'array'
    AND jsonb_array_length(req->'messages') = 2
    AND req->'messages'->0->>'role' = 'system'
    AND req->'messages'->1->>'role' = 'user'
    AND coalesce(resp #>> '{choices,0,message,tool_calls,0,id}', '') <> ''
),
cont AS (
  SELECT attempt_id,
         req->'messages'->0 AS msg0,
         req->'messages'->1 AS msg1,
         req->'messages'->2->'tool_calls'->0->>'id' AS tool_id
  FROM cand
  WHERE jsonb_typeof(req->'messages') = 'array'
    AND jsonb_array_length(req->'messages') >= 3
    AND req->'messages'->0->>'role' = 'system'
    AND req->'messages'->1->>'role' = 'user'
    AND req->'messages'->2->>'role' = 'assistant'
    AND coalesce(req->'messages'->2->'tool_calls'->0->>'id', '') <> ''
    AND EXISTS (
      SELECT 1
      FROM jsonb_array_elements(req->'messages') m
      WHERE m->>'role' = 'tool'
        AND m->>'tool_call_id' = req->'messages'->2->'tool_calls'->0->>'id'
    )
),
chain AS (
  -- Roots with at least one prefix-identical continuation whose tool_call id
  -- is unambiguous across all candidate roots.
  SELECT r.attempt_id AS root_id, r.tool_id, r.msg0, r.msg1
  FROM root r
  WHERE EXISTS (
      SELECT 1 FROM cont c
      WHERE c.tool_id = r.tool_id
        AND c.msg0 IS NOT DISTINCT FROM r.msg0
        AND c.msg1 IS NOT DISTINCT FROM r.msg1
    )
    AND (SELECT count(*) FROM root r2 WHERE r2.tool_id = r.tool_id) = 1
),
final AS (
  SELECT root_id, root_id AS member_id FROM chain
  UNION ALL
  SELECT ch.root_id, c.attempt_id
  FROM chain ch
  JOIN cont c
    ON c.tool_id = ch.tool_id
   AND c.msg0 IS NOT DISTINCT FROM ch.msg0
   AND c.msg1 IS NOT DISTINCT FROM ch.msg1
)
UPDATE llm_call l
SET trace_id = f.root_id::text
FROM final f
WHERE l.attempt_id = f.member_id
  AND coalesce(l.trace_id, '') = '';

-- +goose Down
-- Undo is limited to the rows this migration backfilled: the same legacy
-- shape, still carrying the root attempt_id as trace_id. Those revert to the
-- empty legacy marker; bodies and every other row are never touched, and the
-- trace_id column itself (owned by 013) is not dropped.

WITH cand AS (
  SELECT attempt_id,
         request_body::jsonb AS req,
         response_body::jsonb AS resp
  FROM llm_call
  WHERE status = 'ok'
    AND request_parts = 0
    AND response_parts = 0
    AND pg_input_is_valid(request_body, 'jsonb')
    AND pg_input_is_valid(response_body, 'jsonb')
),
root AS (
  SELECT attempt_id,
         req->'messages'->0 AS msg0,
         req->'messages'->1 AS msg1,
         resp #>> '{choices,0,message,tool_calls,0,id}' AS tool_id
  FROM cand
  WHERE jsonb_typeof(req->'messages') = 'array'
    AND jsonb_array_length(req->'messages') = 2
    AND req->'messages'->0->>'role' = 'system'
    AND req->'messages'->1->>'role' = 'user'
    AND coalesce(resp #>> '{choices,0,message,tool_calls,0,id}', '') <> ''
),
cont AS (
  SELECT attempt_id,
         req->'messages'->0 AS msg0,
         req->'messages'->1 AS msg1,
         req->'messages'->2->'tool_calls'->0->>'id' AS tool_id
  FROM cand
  WHERE jsonb_typeof(req->'messages') = 'array'
    AND jsonb_array_length(req->'messages') >= 3
    AND req->'messages'->0->>'role' = 'system'
    AND req->'messages'->1->>'role' = 'user'
    AND req->'messages'->2->>'role' = 'assistant'
    AND coalesce(req->'messages'->2->'tool_calls'->0->>'id', '') <> ''
    AND EXISTS (
      SELECT 1
      FROM jsonb_array_elements(req->'messages') m
      WHERE m->>'role' = 'tool'
        AND m->>'tool_call_id' = req->'messages'->2->'tool_calls'->0->>'id'
    )
),
chain AS (
  SELECT r.attempt_id AS root_id, r.tool_id, r.msg0, r.msg1
  FROM root r
  WHERE EXISTS (
      SELECT 1 FROM cont c
      WHERE c.tool_id = r.tool_id
        AND c.msg0 IS NOT DISTINCT FROM r.msg0
        AND c.msg1 IS NOT DISTINCT FROM r.msg1
    )
    AND (SELECT count(*) FROM root r2 WHERE r2.tool_id = r.tool_id) = 1
),
final AS (
  SELECT root_id, root_id AS member_id FROM chain
  UNION ALL
  SELECT ch.root_id, c.attempt_id
  FROM chain ch
  JOIN cont c
    ON c.tool_id = ch.tool_id
   AND c.msg0 IS NOT DISTINCT FROM ch.msg0
   AND c.msg1 IS NOT DISTINCT FROM ch.msg1
)
UPDATE llm_call l
SET trace_id = ''
FROM final f
WHERE l.attempt_id = f.member_id
  AND l.trace_id = f.root_id::text;
