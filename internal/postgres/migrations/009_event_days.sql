-- +goose Up
-- Dates of chronicle events come from the posts themselves. A dated revision
-- carries the recognised ISO day; the game calendar is the maximum day of the
-- active (latest, not voided) dated revisions. Before the first accepted
-- dated post the manual calendar is kept unchanged: coalesce below never
-- overwrites game_day when no dated revision exists.

ALTER TABLE pub_revision ADD COLUMN IF NOT EXISTS dated boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE pub_revision DROP COLUMN IF EXISTS dated;
