# Replay E2E (isolated)

A reproducible, isolated end-to-end replay of a Telegram Desktop chat export
(`result.json`) through the **real** Bot API polling path of the game process.
No real Telegram, no real LLM (unless you opt in), no data leaves the machine.

## What it does

1. `convert.py` reads the export from an **absolute path given at run time**
   (`REPLAY_JSON`), never from the repository, and writes an anonymized update
   stream into a temporary work dir:
   - participants become synthetic ids (`1001…`) with masked display names;
   - the chat becomes a synthetic supergroup, the admin a synthetic host `900`;
   - message ids are renumbered, reply chains are rewritten consistently;
   - a message belongs to the events tree only when its reply chain reaches
     the «События» root, and to the battle tree when the chain reaches the
     battle topic root; every other tree is excluded;
   - service messages, empty texts and media-only messages are never texts;
   - `sender_tag` does not exist in exports, so a stable subset of players
     gets simulated tags.
2. The mock (`mock/`) is a Telegram Bot API (`getUpdates` polling, `sendMessage`,
   `getMe`) plus an [OI]-compatible chat endpoint. It serves one update per poll
   like the real API and can re-serve an update to prove duplicate suppression.
3. `run.sh` builds the local images from one `VERSION`/`LOCAL_TAG` pair
   (`local-<git sha>`, override with `REPLAY_VERSION`), starts a throwaway
   compose project with test containers, a test database and the web panel on
   loopback `127.0.0.1:18082` only, drives `/start`, `/reg`, the event posts,
   the battle topic, the battle registration (and `/resolve` as the
   calculation fallback of the `/battle JP CN` mode), re-serves the `/reg`
   update and asserts:
   - the events tree and battle inputs in the database match the anonymized
     expectation exactly (no excluded branch leaks in, no duplicates), and the
     total accounting includes every text the live filter held back;
   - the draft is delivered to the initiating host DM and never published —
     delivery status and addressee are judged from the delivery markup, never
     from any AI wording;
   - every LLM attempt (not only the first five) carries a full request and
     response body, a real replayed input, a terminal outcome and — in live
     mode — a real token accounting and a `200` from the real model;
   - in live mode a failed status is terminal but never a success: the battle
     calculation must land in a real outcome and every accepted extract must
     carry an effect set;
   - the panel journal served through the session (`/api/llmcalls` plus every
     `/api/llmcalls/{id}` detail) equals the database bodies exactly, which
     also proves split-body reassembly;
   - accepted effects are complete assertions (subject, key, op, value, real
     source quote) and unresolved entries are references, never invented
     facts;
   - `/api/overview`, `/api/events` (all messages, not the first five),
     `/api/players` and `/api/knowledge` work and carry the replayed content;
   - no secret appears in any container log.

   `REPLAY_BIND_WAR=1` registers the battle with `/bind_war` instead of
   `/battle JP CN` and drives the real user path end to end: the update
   carries the topic name «Японо-китайский конфликт» in the reply metadata,
   the service derives the parties itself (the verifier asserts exactly the
   `JP`/`CN` pair, the Japanese side at the Japanese author and Germany
   never on the Chinese side), the bot answers with a private
   `bind_war_dm` status carrying the «Рассчитать» button — the mock
   preserves the `message_id` and the raw `reply_markup` — and the driver
   waits for that private button and presses it with a real
   `callback_query` of the host: correct `update_id`, the bot's message
   reference and the action-token `callback_data`. `/resolve` is never sent
   on this path; the fallback `/resolve` stays only in the `/battle JP CN`
   mode, and each side's inputs bind back to one consistent simulated tag
   from the content of historical game posts.

## Offline run (default)

```
REPLAY_JSON=/abs/path/result.json sh tests/replay/run.sh
```

The mock model answers schema-valid fixed JSON; the whole run stays offline.

## Opt-in live provider

Run manually, once, after the offline run passes. The key is read from the
environment only, written solely into a temporary `0600` config outside every
docker context, never echoed, logged, stored or committed:

```
REPLAY_JSON=/abs/path/result.json REPLAY_LIVE=1 LLM_API_KEY=... sh tests/replay/run.sh
```

In live mode the provider is `https://cla.de.bober.cc/v1`, model
`deepseek-v4.1-flash`, `reasoning_effort: low`. **Only explicit game orders to
divisions go to the provider** — result requests, neural-network / bot
metatexts, off-topic chatter, private chats, other branches, names and links
never leave the machine, and the run refuses to start when the filter would
not leave at least one game order of Japanese divisions. Tags are derived from
the weighted frequency of countries inside the author's own game posts (the
header and the first country in a post weigh double, an explicit division
order decides); the author of Japanese division orders is Japan and the author
of German ones is Germany. The run then additionally verifies every attempt
against the database, the real API details and the real confirmed effects;
fake Telegram is used exactly as offline.

## Notes

- Nothing is committed; the work dir, mock image and compose project are
  removed on exit (`REPLAY_KEEP=1` keeps them for local diagnosis).
- Ports: web `127.0.0.1:18082`, mock control `127.0.0.1:18083` (override with
  `REPLAY_WEB_PORT` / `REPLAY_MOCK_PORT`).
- No live credentials, no `config.yml`, no `test-data/` content is read from
  the repository.
