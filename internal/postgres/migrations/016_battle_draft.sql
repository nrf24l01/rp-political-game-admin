-- +goose Up
-- The accepted private draft of one calculation, stored when the game
-- reserves the delivery: keyed by the frozen snapshot the job carries. The
-- wars detail shows it preferentially over the raw provider HTTP answer;
-- one row per calculation attempt, never mutated afterwards.
create table if not exists battle_draft (
    input_id   text primary key,
    battle     jsonb not null,
    created_at timestamptz not null default now()
);

-- +goose Down
drop table battle_draft;
