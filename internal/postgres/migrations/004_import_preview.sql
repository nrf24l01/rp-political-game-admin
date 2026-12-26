-- +goose Up
-- Binds an import confirmation to the exact file hash the admin previewed.
CREATE TABLE IF NOT EXISTS import_preview (
    game_id bigint NOT NULL REFERENCES game,
    user_id bigint NOT NULL,
    file_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (game_id, user_id)
);

-- +goose Down
DROP TABLE IF EXISTS import_preview;
