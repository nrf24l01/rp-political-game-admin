-- Проект ядра хранения для PostgreSQL. Не полная миграция сервиса.
CREATE TABLE game (
 id bigint PRIMARY KEY, tg_chat bigint NOT NULL UNIQUE, events_thread bigint NOT NULL,
 admin_user bigint NOT NULL, admin_dm bigint, tz text NOT NULL,
 game_day date NOT NULL, head bigint NOT NULL DEFAULT 0, ready bigint NOT NULL DEFAULT 0,
 access_revision bigint NOT NULL DEFAULT 0, config_revision bigint NOT NULL DEFAULT 0,
 config jsonb NOT NULL, CHECK (ready <= head)
);
CREATE TABLE country (
 game_id bigint REFERENCES game, code text, title text NOT NULL, player_id bigint,
 npc_order smallint, active boolean NOT NULL DEFAULT true, PRIMARY KEY(game_id,code),
 UNIQUE(game_id,npc_order), CHECK (player_id IS NULL OR npc_order IS NULL)
);
CREATE TABLE tg_seen (bot_id bigint, update_id bigint, received_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(bot_id,update_id));
CREATE TABLE pub_revision (
 game_id bigint REFERENCES game, msg_id bigint, rev int, seq bigint NOT NULL,
 posted_at timestamptz NOT NULL, edited_at timestamptz, game_day date NOT NULL,
 author_id bigint, origin text NOT NULL CHECK(origin IN ('player','admin','npc','import')),
 body text NOT NULL, voided boolean NOT NULL DEFAULT false,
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
 body text NOT NULL, disabled boolean NOT NULL DEFAULT false,
 PRIMARY KEY(game_id,id,rev), CHECK(end_day IS NULL OR end_day > start_day)
);
-- До привязки нового топика. Нет пути в публичный поиск или snapshot.
CREATE TABLE thread_buffer (
 game_id bigint REFERENCES game, thread_id bigint, msg_id bigint, author_id bigint,
 body text NOT NULL, sent_at timestamptz NOT NULL, edited_at timestamptz,
 expires_at timestamptz NOT NULL, PRIMARY KEY(game_id,thread_id,msg_id)
);
CREATE INDEX thread_buffer_expiry ON thread_buffer(expires_at);
CREATE TABLE battle (
 game_id bigint REFERENCES game, thread_id bigint, round_no int, battle_no bigint NOT NULL, party_a text, party_b text,
 UNIQUE(game_id,battle_no,round_no),
 status text NOT NULL, cutoff bigint, version bigint NOT NULL DEFAULT 0,
 PRIMARY KEY(game_id,thread_id,round_no)
);
CREATE TABLE battle_input (
 game_id bigint, thread_id bigint, round_no int, msg_id bigint, rev int,
 source_chat bigint NOT NULL, part_no smallint NOT NULL DEFAULT 0, side text NOT NULL CHECK(side IN ('A','B','admin','unknown')), body text NOT NULL,
 sent_at timestamptz NOT NULL, PRIMARY KEY(game_id,thread_id,round_no,source_chat,msg_id,rev,part_no),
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
 error_code text, UNIQUE(game_id,kind,dedup)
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
 result_id uuid PRIMARY KEY, job_id uuid NOT NULL REFERENCES job, attempt_id uuid NOT NULL,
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
 body text NOT NULL, expires_at timestamptz NOT NULL
);
-- Дополнить миграциями для данных сценария, ролей, версий пересборки и поправок к разборам.
CREATE TABLE public_evidence (
 job_id uuid REFERENCES job, attempt_id uuid, source_id text,
 PRIMARY KEY(job_id,attempt_id,source_id)
);
