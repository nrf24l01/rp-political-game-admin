-- +goose Up
CREATE TABLE game (
 id bigint PRIMARY KEY, tg_chat bigint NOT NULL UNIQUE, events_thread bigint NOT NULL,
 admin_user bigint NOT NULL, admin_dm bigint, tz text NOT NULL,
 game_day date NOT NULL, head bigint NOT NULL DEFAULT 0, ready bigint NOT NULL DEFAULT 0,
 access_revision bigint NOT NULL DEFAULT 0, config_revision bigint NOT NULL DEFAULT 0,
 config jsonb NOT NULL, CHECK (ready <= head), generation bigint NOT NULL DEFAULT 1,
 enabled_at timestamptz, blocked boolean NOT NULL DEFAULT false, last_post timestamptz
);
CREATE TABLE country (
 game_id bigint REFERENCES game, code text, title text NOT NULL, player_id bigint,
 npc_order smallint, active boolean NOT NULL DEFAULT true, npc_enabled boolean NOT NULL DEFAULT true, profile jsonb, PRIMARY KEY(game_id,code),
 UNIQUE(game_id,npc_order), CHECK (player_id IS NULL OR npc_order IS NULL)
);
CREATE TABLE tg_seen (bot_id bigint, update_id bigint, received_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(bot_id,update_id));
CREATE TABLE pub_revision (
 game_id bigint REFERENCES game, msg_id bigint, rev int, seq bigint NOT NULL,
 posted_at timestamptz NOT NULL, edited_at timestamptz, game_day date NOT NULL,
 author_id bigint, origin text NOT NULL CHECK(origin IN ('player','admin','npc','import')),
 body text NOT NULL, voided boolean NOT NULL DEFAULT false, country text, update_id bigint NOT NULL DEFAULT 0,
 PRIMARY KEY(game_id,msg_id,rev), UNIQUE(game_id,seq)
);
CREATE INDEX pub_text ON pub_revision USING gin(to_tsvector('russian',body));
CREATE TABLE effect_set (
 game_id bigint, msg_id bigint, rev int, generation bigint,
 input_hash text NOT NULL, bundle text NOT NULL, effects jsonb NOT NULL, unresolved jsonb NOT NULL,
 PRIMARY KEY(game_id,msg_id,rev,generation),
 FOREIGN KEY(game_id,msg_id,rev) REFERENCES pub_revision
);
-- Каждый снимок содержит весь маленький справочник по состоянию на текущий игровой день.
-- Значения и интервалы для прошлых дат восстанавливаются по effect_set и ревизиям.
CREATE TABLE snapshot (
 game_id bigint REFERENCES game, seq bigint, game_day date NOT NULL, facts jsonb NOT NULL,
 plans jsonb NOT NULL, source_map jsonb NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(game_id,seq)
);
CREATE TABLE restricted_note (
 game_id bigint REFERENCES game, id uuid, rev int, start_day date NOT NULL, end_day date,
 audience bigint[] NOT NULL, country_scopes text[] NOT NULL DEFAULT ARRAY[]::text[],
 body text NOT NULL, disabled boolean NOT NULL DEFAULT false, parties text[] NOT NULL, arbiter boolean NOT NULL DEFAULT false,
 region text, strict boolean NOT NULL DEFAULT false,
 PRIMARY KEY(game_id,id,rev), CHECK(end_day IS NULL OR end_day > start_day)
);
-- До привязки нового топика. Нет пути в публичный поиск или snapshot.
CREATE TABLE thread_buffer (
 game_id bigint REFERENCES game, thread_id bigint, msg_id bigint, author_id bigint,
 body text NOT NULL, sent_at timestamptz NOT NULL, edited_at timestamptz,
 expires_at timestamptz NOT NULL, update_id bigint NOT NULL, PRIMARY KEY(game_id,thread_id,msg_id)
);
CREATE INDEX thread_buffer_expiry ON thread_buffer(expires_at);
CREATE TABLE battle (
 game_id bigint REFERENCES game, thread_id bigint, round_no int, battle_no bigint NOT NULL, party_a text, party_b text,
 UNIQUE(game_id,battle_no,round_no),
 status text NOT NULL, cutoff bigint, version bigint NOT NULL DEFAULT 0, closed_at timestamptz,
 PRIMARY KEY(game_id,thread_id,round_no)
);
CREATE TABLE battle_input (
 game_id bigint, thread_id bigint, round_no int, msg_id bigint, rev int,
 source_chat bigint NOT NULL, part_no smallint NOT NULL DEFAULT 0, side text NOT NULL CHECK(side IN ('A','B','admin','unknown')), body text NOT NULL,
 sent_at timestamptz NOT NULL, edited_at timestamptz, update_id bigint NOT NULL, author_id bigint NOT NULL,
 PRIMARY KEY(game_id,thread_id,round_no,source_chat,msg_id,rev,part_no),
 FOREIGN KEY(game_id,thread_id,round_no) REFERENCES battle
);
-- Состояние исполнения и контроль повторов. Задачи выполняют только consumers JetStream.
CREATE TABLE job (
 id uuid PRIMARY KEY, game_id bigint NOT NULL REFERENCES game,
 kind text NOT NULL CHECK (kind IN ('extract','battle','npc','answer')),
 dedup text NOT NULL, input_id text NOT NULL, expected jsonb NOT NULL,
 status text NOT NULL CHECK(status IN ('pending','active','accepted','sending','done',
                                       'unknown','failed','superseded','missed')),
 current_attempt uuid, last_stream text, last_sequence bigint NOT NULL DEFAULT 0, last_delivery bigint NOT NULL DEFAULT 0,
 bundle_version text NOT NULL, expires_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 generation bigint NOT NULL, failures int NOT NULL DEFAULT 0, meta jsonb NOT NULL, wire bytea NOT NULL,
 error_code text, UNIQUE(game_id,kind,dedup,generation)
);
CREATE TABLE bus_outbox (
 event_id uuid PRIMARY KEY, job_id uuid NOT NULL UNIQUE REFERENCES job,
 subject text NOT NULL CHECK(subject IN ('ai.v1.jobs.extract','ai.v1.jobs.npc',
   'ai.v1.jobs.battle','ai.v1.jobs.answer')),
 created_at timestamptz NOT NULL DEFAULT now(), published_at timestamptz,
 retry_at timestamptz NOT NULL DEFAULT now(), attempts int NOT NULL DEFAULT 0
);
CREATE INDEX outbox_pending ON bus_outbox(retry_at,created_at) WHERE published_at IS NULL;
CREATE TABLE result_inbox (
 result_id uuid PRIMARY KEY, job_id uuid NOT NULL, attempt_id uuid NOT NULL,
 received_at timestamptz NOT NULL DEFAULT now(), disposition text NOT NULL
);
CREATE UNIQUE INDEX one_accepted_result ON result_inbox(job_id) WHERE disposition='accepted';
CREATE TABLE npc_slot (
 game_id bigint, local_day date, cycle smallint CHECK(cycle IN (0,1)), country_code text,
 due_at timestamptz NOT NULL, status text NOT NULL,
 job_id uuid UNIQUE REFERENCES job, generation int NOT NULL DEFAULT 0,
 PRIMARY KEY(game_id,local_day,cycle,country_code),
 FOREIGN KEY(game_id,country_code) REFERENCES country(game_id,code)
);
CREATE TABLE delivery (
 job_id uuid PRIMARY KEY REFERENCES job, mode text NOT NULL CHECK(mode IN ('npc','dm','answer')),
 status text NOT NULL CHECK(status IN ('prepared','sending','sent','unknown','failed','superseded')),
 public_text text, tg_msg_ids bigint[] NOT NULL DEFAULT '{}', started_at timestamptz, sent_at timestamptz,
 CHECK (mode='npc' OR public_text IS NULL)
);
CREATE TABLE question_input (
 id uuid PRIMARY KEY, game_id bigint NOT NULL REFERENCES game,
 chat_id bigint NOT NULL, thread_id bigint, user_id bigint NOT NULL,
 body text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL
);
CREATE TABLE public_evidence (
 job_id uuid REFERENCES job, attempt_id uuid, source_id text,
 PRIMARY KEY(job_id,attempt_id,source_id)
);
CREATE TABLE scenario (version text PRIMARY KEY, data jsonb NOT NULL, imported_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE geo (version text REFERENCES scenario, id text, names text[] NOT NULL, valid_from date NOT NULL,
 valid_until date NOT NULL, source text NOT NULL, data jsonb NOT NULL, PRIMARY KEY(version,id), CHECK(valid_from<=valid_until));
CREATE TABLE projection (generation bigint PRIMARY KEY, position bigint NOT NULL, state jsonb NOT NULL);
CREATE TABLE correction (msg_id bigint, rev int, generation bigint, data jsonb NOT NULL, PRIMARY KEY(msg_id,rev,generation));
CREATE TABLE assistant (user_id bigint PRIMARY KEY);
CREATE TABLE action (token uuid PRIMARY KEY, user_id bigint NOT NULL, chat_id bigint NOT NULL, version bigint NOT NULL,
 expires_at timestamptz NOT NULL, command text NOT NULL, data jsonb);
CREATE TABLE ui_state (user_id bigint PRIMARY KEY, flow text NOT NULL, step text NOT NULL,
 data jsonb NOT NULL DEFAULT '{}'::jsonb, expires_at timestamptz NOT NULL, updated_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE excluded_thread (thread_id bigint PRIMARY KEY);
CREATE TABLE thread_name (thread_id bigint PRIMARY KEY,title text NOT NULL);
CREATE TABLE frozen (id uuid PRIMARY KEY, thread_id bigint NOT NULL, round_no int NOT NULL, revisions jsonb NOT NULL, day date NOT NULL, map_version text NOT NULL);
CREATE INDEX job_running ON job(expires_at) WHERE status IN ('pending','active','sending','accepted');
CREATE INDEX latest_rev ON pub_revision(game_id,msg_id,rev DESC);
CREATE INDEX slot_due ON npc_slot(due_at) WHERE status IN ('waiting','prepared','active');
CREATE UNIQUE INDEX one_sender ON npc_slot(game_id) WHERE status='sending';
-- +goose Down
DROP TABLE ui_state, frozen, thread_name, excluded_thread, action, assistant, correction, projection, geo, scenario,
 public_evidence, question_input, delivery, npc_slot, result_inbox, bus_outbox, job, battle_input, battle,
 thread_buffer, restricted_note, snapshot, effect_set, pub_revision, tg_seen, country, game;
