-- +goose Up
-- Multi-admin support. The primary owner (telegram.admin_user_id) stays the
-- sole row in game.admin_user; every other trusted host from
-- telegram.admin_user_ids gets a row here. Telegram DMs stay per-host, so a
-- second host starting the bot never overwrites the first one's DM.

CREATE TABLE IF NOT EXISTS admin_host (
  user_id bigint PRIMARY KEY,
  dm_chat bigint NOT NULL DEFAULT 0,
  added_at timestamptz NOT NULL DEFAULT now()
);

-- Battle drafts are confidential to the initiating host: remember who froze
-- the round. Rows without an initiator (legacy data, NPC) keep the shared
-- admin_dm fallback.
ALTER TABLE battle ADD COLUMN IF NOT EXISTS initiator bigint NOT NULL DEFAULT 0;

-- Command dedupe per chat+message: an edited_message carries a new update_id
-- for the same chat+message pair, and re-running its command must not send a
-- second confirmation. Real post edits (events thread) are exempt.
CREATE TABLE IF NOT EXISTS cmd_seen (
  chat_id bigint NOT NULL, msg_id bigint NOT NULL, command text NOT NULL,
  seen_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY(chat_id, msg_id, command)
);

-- Countries beyond the scenario's seed codes. code is system-assigned from
-- the title; titles are editable. legacy=false marks host-created entries
-- that the scenario seed does not know.
CREATE TABLE IF NOT EXISTS country_title (
  code text PRIMARY KEY,
  title text NOT NULL,
  aliases text[] NOT NULL DEFAULT ARRAY[]::text[],
  legacy boolean NOT NULL DEFAULT false,
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- Observed Telegram tags: the historical tag of a message plus the current
-- getChatMember hint, kept apart. source names where the tag came from.
CREATE TABLE IF NOT EXISTS observed_tag (
  game_id bigint, tag text NOT NULL, author_id bigint NOT NULL,
  source text NOT NULL CHECK (source IN ('message','getchatmember','manual')),
  author_name text NOT NULL DEFAULT '',
  first_seen timestamptz NOT NULL DEFAULT now(),
  last_seen timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY(tag, author_id, source)
);
CREATE INDEX IF NOT EXISTS observed_tag_author ON observed_tag(author_id);

-- Manual tag→country assignments always win over the automatic resolution.
ALTER TABLE player_tag ADD COLUMN IF NOT EXISTS manual boolean NOT NULL DEFAULT false;

-- Existing bindings were created through the UI (source 'manual' in 005) or
-- by the host on Telegram: they are manual decisions and must keep priority
-- over the automatic tag resolution.
UPDATE player_tag SET manual = true WHERE source IN ('manual', 'getchatmember');



-- Every actual provider HTTP attempt, with full bodies. Authorization
-- headers and provider keys are never stored; bodies are redacted
-- defensively on write. attempt_id is unique: redelivery is ignored.
CREATE TABLE IF NOT EXISTS llm_call (
  attempt_id uuid PRIMARY KEY,
  started_at timestamptz NOT NULL,
  finished_at timestamptz,
  model text NOT NULL,
  stage text NOT NULL,
  task text NOT NULL DEFAULT '',
  status text NOT NULL CHECK (status IN ('ok','error','timeout','incomplete')),
  http_status int,
  request_body text NOT NULL DEFAULT '',
  response_body text NOT NULL DEFAULT '',
  error text NOT NULL DEFAULT '',
  tokens_in int NOT NULL DEFAULT 0,
  tokens_out int NOT NULL DEFAULT 0,
  cost_usd double precision,
  duration_ms int NOT NULL DEFAULT 0,
  -- Expected part counts for oversized bodies carried by the metadata head:
  -- 0 means the body travels whole inside the record (or is empty). Both
  -- counts are stored so a lost part is detectable on read.
  request_parts int NOT NULL DEFAULT 0,
  response_parts int NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS llm_call_started ON llm_call(started_at DESC);
CREATE INDEX IF NOT EXISTS llm_call_stage ON llm_call(stage, started_at DESC);
CREATE INDEX IF NOT EXISTS llm_call_status ON llm_call(status, started_at DESC);
-- For databases provisioned before the part counts existed.
ALTER TABLE llm_call ADD COLUMN IF NOT EXISTS request_parts int NOT NULL DEFAULT 0;
ALTER TABLE llm_call ADD COLUMN IF NOT EXISTS response_parts int NOT NULL DEFAULT 0;

-- Oversized journal bodies travel in ordered parts; the detail view
-- assembles them. Parts are idempotent on (attempt, field, part).
CREATE TABLE IF NOT EXISTS llm_call_part (
  attempt_id uuid NOT NULL,
  field text NOT NULL CHECK (field IN ('request_body','response_body')),
  part int NOT NULL,
  text text NOT NULL,
  PRIMARY KEY(attempt_id, field, part)
);

-- Countries affected by one event revision. A post may touch several
-- countries; the author's country and extraction effects are recorded
-- separately from the single author column.
CREATE TABLE IF NOT EXISTS post_country (
  game_id bigint, msg_id bigint NOT NULL, rev int NOT NULL, code text NOT NULL,
  source text NOT NULL DEFAULT 'author' CHECK (source IN ('author','effect','host')),
  PRIMARY KEY(msg_id, rev, code)
);
