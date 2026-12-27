-- +goose Up
-- Web admin UI: historical sender tags, tag→country mapping history and the
-- prepared Telegram Desktop import batches. Legacy files stay compatible:
-- every added column has a default.

ALTER TABLE pub_revision ADD COLUMN IF NOT EXISTS sender_tag text NOT NULL DEFAULT '';
ALTER TABLE thread_buffer ADD COLUMN IF NOT EXISTS sender_tag text NOT NULL DEFAULT '';

-- Историческая привязка тега автора к стране. active помечает текущую
-- привязку; прошлые строки остаются для реконструкции владения на дату.
CREATE TABLE IF NOT EXISTS player_tag (
  game_id bigint REFERENCES game, tag text NOT NULL, player_id bigint NOT NULL,
  country text, author_id bigint, set_by bigint NOT NULL, set_at timestamptz NOT NULL DEFAULT now(),
  active boolean NOT NULL DEFAULT true, source text NOT NULL DEFAULT 'manual',
  PRIMARY KEY(game_id, tag, set_at)
);
CREATE INDEX IF NOT EXISTS player_tag_active ON player_tag(game_id) WHERE active;

-- Подготовленный импорт result.json: сохраняется до подтверждения, коммитится
-- порциями, чтобы разбор шёл в фоне с прогрессом и паузой.
CREATE TABLE IF NOT EXISTS web_import_batch (
  id uuid PRIMARY KEY, game_id bigint NOT NULL REFERENCES game,
  created_by bigint NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
  items jsonb NOT NULL, total int NOT NULL, done int NOT NULL DEFAULT 0,
  status text NOT NULL CHECK (status IN ('prepared','running','paused','done','failed')),
  error text
);
