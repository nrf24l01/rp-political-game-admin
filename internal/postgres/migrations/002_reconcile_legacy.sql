-- +goose Up
-- Reconciles schema differences between released copies of 001_core.sql.
-- The published 001 is never edited. IF NOT EXISTS alone does not prove the
-- expected type, so the column is checked through the catalog first.

-- +goose StatementBegin
DO $$
DECLARE
    kind text;
BEGIN
    SELECT data_type INTO kind
    FROM information_schema.columns
    WHERE table_schema = current_schema()
      AND table_name = 'country'
      AND column_name = 'npc_enabled';
    IF kind IS NULL THEN
        ALTER TABLE country ADD COLUMN npc_enabled boolean NOT NULL DEFAULT true;
    ELSIF kind <> 'boolean' THEN
        RAISE EXCEPTION 'incompatible_schema: country.npc_enabled is %, expected boolean', kind;
    END IF;
END $$;
-- +goose StatementEnd

-- Tables added to 001 after its first publication. Existing rows are kept.
CREATE TABLE IF NOT EXISTS ui_state (
    user_id bigint PRIMARY KEY, flow text NOT NULL, step text NOT NULL,
    data jsonb NOT NULL DEFAULT '{}'::jsonb, expires_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS action (
    token uuid PRIMARY KEY, user_id bigint NOT NULL, chat_id bigint NOT NULL,
    version bigint NOT NULL, expires_at timestamptz NOT NULL, command text NOT NULL, data jsonb
);
CREATE TABLE IF NOT EXISTS assistant (user_id bigint PRIMARY KEY);
CREATE TABLE IF NOT EXISTS excluded_thread (thread_id bigint PRIMARY KEY);
CREATE TABLE IF NOT EXISTS thread_name (thread_id bigint PRIMARY KEY, title text NOT NULL);
ALTER TABLE question_input ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT now();
CREATE INDEX IF NOT EXISTS latest_rev ON pub_revision(game_id, msg_id, rev DESC);
CREATE INDEX IF NOT EXISTS job_running ON job(expires_at) WHERE status IN ('pending','active','sending','accepted');
CREATE INDEX IF NOT EXISTS slot_due ON npc_slot(due_at) WHERE status IN ('waiting','prepared','active');

-- +goose Down
-- No destructive Down for user data. The column and tables are additive.
SELECT 1;
