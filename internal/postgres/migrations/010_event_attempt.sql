-- +goose Up
-- The event-date attempt watermark. One row per (chat, message): the newest
-- Telegram update of that message whose date probe was already applied under
-- the transaction. An answer of an outdated attempt — a redelivery, a retry
-- or an edit that Telegram has since superseded, including a previously
-- rejected one — is never applied on top of a newer update.
create table if not exists event_watermark (
    chat_id   bigint      not null,
    msg_id    bigint      not null,
    update_id bigint      not null,
    edited_at timestamptz,
    day       date,
    primary key (chat_id, msg_id)
);

-- +goose Down
drop table event_watermark;
