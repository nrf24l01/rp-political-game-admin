-- +goose Up
-- Recoverable Telegram replies. The transaction records the intent; the network
-- send happens outside it. No secret body, tactic or private answer is stored:
-- private AI results use the existing delivery table with public_text NULL.
CREATE TABLE IF NOT EXISTS delivery_intent (
    id uuid PRIMARY KEY,
    bot_id bigint NOT NULL,
    update_id bigint NOT NULL,
    ordinal int NOT NULL,
    chat_id bigint NOT NULL,
    thread_id bigint NOT NULL DEFAULT 0,
    reply_to bigint NOT NULL DEFAULT 0,
    edit_msg bigint NOT NULL DEFAULT 0,
    body text NOT NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','sending','sent','unknown','rejected')),
    attempts int NOT NULL DEFAULT 0,
    tg_msg_id bigint,
    error_code text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (bot_id, update_id, ordinal)
);
CREATE INDEX IF NOT EXISTS delivery_intent_pending
    ON delivery_intent(created_at) WHERE status IN ('pending','sending');

-- +goose Down
DROP TABLE IF EXISTS delivery_intent;
