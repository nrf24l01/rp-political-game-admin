-- +goose Up
-- explicit_side marks the inputs that keep their side across a side
-- change: the host's trusted [A]/[B] label, the /a and /b commands and
-- the admin's own вводная. The flag is written when the input is stored;
-- false means the side was resolved automatically, so the input follows
-- the new parties.

ALTER TABLE battle_input ADD COLUMN IF NOT EXISTS explicit_side boolean NOT NULL DEFAULT false;

-- The historical sides have no provenance: there is no reliable way to
-- tell a host's /a or /b from an automatically resolved side, so every
-- existing A/B input is preserved as an explicit marking. A side change
-- keeps them; the host can always re-mark the round.
UPDATE battle_input SET explicit_side = true WHERE side in ('A','B') AND NOT explicit_side;
