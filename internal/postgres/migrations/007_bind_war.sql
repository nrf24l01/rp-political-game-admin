-- +goose Up
-- Historical sender tags travel with the battle inputs themselves: when
-- the two sides of a bound battle are decided later (/bind_war without
-- trusted evidence, sides from later messages), the stored unknown inputs
-- are redistributed through their authors' real assignments and these
-- stored historical tags — never through a current getChatMember hint.

ALTER TABLE battle_input ADD COLUMN IF NOT EXISTS sender_tag text NOT NULL DEFAULT '';

-- Button keyboards travel with the delivery intents: a menu sent through
-- the Handle path (for example the «Рассчитать» button of /bind_war in the
-- initiator's DM) keeps its buttons after the commit.
ALTER TABLE delivery_intent ADD COLUMN IF NOT EXISTS buttons jsonb NOT NULL DEFAULT '[]';
