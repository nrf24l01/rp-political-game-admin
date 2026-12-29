-- +goose Up
-- Links of accepted public events to their war conflict. One row per
-- accepted public message: a message stays one event across its edits and
-- the link never duplicates. Only posts accepted with a verified signature
-- date land here; a closed conflict accepts nothing and links nothing.
create table if not exists war_post (
    thread_id bigint not null,
    msg_id    bigint primary key
);

-- +goose Down
drop table war_post;
