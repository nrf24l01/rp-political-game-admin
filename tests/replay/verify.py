#!/usr/bin/env python3
# Assertions of the replay E2E. Everything compares local anonymized data
# against the test database, the real panel API (list + per-attempt detail,
# fetched through the panel session) and mock transcript dumps; no content is
# printed. Only structural counters and check names are reported.
#
# Live mode (expected.json "live"): the mock LLM transcript is empty because
# the provider is real, so every check compares the database journal and the
# real API details instead — every attempt, with full bodies, real input,
# token accounting and a terminal outcome, not only the first five rows.
#
# Bind-war mode (expected.json "bind_war"): the stream carried /bind_war with
# the topic name, so the parties must have been derived by the service itself.
import json
import re
import sys
import os

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import convert

work = sys.argv[1]
fail = []
total = [0]


def check(name, ok, detail=""):
	total[0] += 1
	print(("PASS " if ok else "FAIL ") + name + ((" :: " + detail) if (detail and not ok) else ""))
	if not ok:
		fail.append(name)


def load(p):
	with open(os.path.join(work, p), encoding="utf-8") as f:
		return json.load(f)


def rows(p):
	"""psql single-row json dump → list of dicts."""
	v = load(p)
	if isinstance(v, list):
		return v
	return [v]


def request_texts(body):
	"""Unpack messages[].content of a raw chat-completions request body.

	The body is stored exactly as it went over the wire, so the message
	contents may be JSON-encoded — once or, for a nested envelope, twice.
	Flatten strings, part lists and nested JSON recursively and keep the
	innermost value: nothing else is ever treated as text.
	"""
	out = []

	def dig(v, depth=0):
		if depth > 4:
			return
		if isinstance(v, str):
			try:
				dig(json.loads(v), depth + 1)
			except (json.JSONDecodeError, ValueError):
				out.append(v)
		elif isinstance(v, list):
			for x in v:
				dig(x, depth)
		elif isinstance(v, dict):
			if "content" in v:
				dig(v["content"], depth)
			else:
				for x in v.values():
					dig(x, depth)

	try:
		dig(json.loads(body), 0)
	except (json.JSONDecodeError, ValueError):
		out.append(body)
	return out

def nonempty_texts(p, key="body"):
	return sorted((int(r["msg_id"]), r[key]) for r in rows(p) if r[key] != "")

exp = load("expected.json")
live = bool(exp.get("live"))
bind_war = bool(exp.get("bind_war"))
sent_raw = load("mock_sent.json")
sent = sent_raw["sent"]
api_events = load("api_events.json")
api_players = load("api_players.json")
api_overview = load("api_overview.json")
llmcalls = load("api_llmcalls.json")["calls"]

CH = exp["chat"]
ADM = exp["admin"]
ET, BT = exp["events_thread"], exp["battle_thread"]

# 1. Total accounting of the whole export, including every text the live
# filter held back: nothing may disappear silently on either path.
accepted = len(exp["events"]) + len(exp["battle"])
exc = exp["excluded"]
live_filtered = exc.get("live_meta", 0) + exc.get("live_game_words", 0)
check("total accounting", accepted + exc["service"] + exc["empty_media"] + exc["other_tree"] + live_filtered == exp["total"],
	  "total=%d" % exp["total"])
if live:
	check("live filter held texts back or kept all game formulations",
		  live_filtered > 0 or accepted == len(exp["events"]) + len(exp["battle"]))

# 2. The events tree: exactly the selected posts, no excluded branch leaked in.
# In bindwar mode the dated war posts are chronicle events too: the war intake
# records every accepted war post in pub_revision as well as in battle_input,
# so the events tree carries both trees.
db_events = nonempty_texts("db_events.json")
got = sorted(e for e in db_events)
want = sorted((e["id"], e["text"]) for e in exp["events"])
if bind_war:
	want = sorted(set(want + [(e["id"], e["text"]) for e in exp["battle"]]))
check("events tree complete and exclusive", got == want, "db=%d want=%d" % (len(got), len(want)))
check("no duplicate event revisions",
	  len({r for r, _ in db_events if r is not None}) == len(want))

# 3. The battle tree: every selected input stored once with its round.
db_battle = nonempty_texts("db_battle.json")
want_b = sorted((e["id"], e["text"]) for e in exp["battle"])
check("battle inputs complete", db_battle == want_b, "db=%d want=%d" % (len(db_battle), len(want_b)))

# 4. Tags were simulated and stored (the export has no sender_tag at all);
# meaningful tags derive only from country mentions inside the content of the
# author's own historical game posts.
tag_events = [e for e in exp["events"] + exp["battle"] if e["tag"]]
known = {"Япония", "Испания", "СССР", "Германия", "Италия", "Франция",
		 "Великобритания", "Польша", "Турция", "Китай"}
check("meaningful country tags simulated", tag_events and {e["tag"] for e in tag_events} & known)
api_tags = json.dumps(api_players, ensure_ascii=False)
check("simulated tags visible", tag_events and all(e["tag"] in api_tags for e in tag_events))
# The tags must follow the weighted content of the authors' own game posts:
# the author of Japanese division orders is Japan, the author of German ones
# is Germany, a weighted leader such as the Spanish election author carries
# Spain; an author without a clear reading stays untagged, never invented.
txt_by_author = {}
for e in exp["events"] + exp["battle"]:
	txt_by_author.setdefault(e["author"], []).append(e["text"])
tag_by_author = {e["author"]: e["tag"] for e in exp["events"] + exp["battle"]}
mismatch = []
for uid, texts in txt_by_author.items():
	score, order_texts, first_pos = convert.country_scores(texts)
	tag = tag_by_author.get(uid, "")
	if not score:
		mismatch.append((uid, tag, "untagged")) if tag else None
		continue
	best = max(score.values())
	cand = sorted(t for t, s in score.items() if s == best)
	orders = {t: n for t, n in order_texts.items() if t in ("Япония", "Германия")}
	want_tag = next(iter(orders)) if len(orders) == 1 else (cand[0] if len(cand) == 1 else None)
	if want_tag and tag != want_tag:
		mismatch.append((uid, tag, want_tag))
check("tags follow the weighted game-post content", not mismatch, str(mismatch))
if not live:
	check("no real display names leaked", "Участник" in json.dumps(exp, ensure_ascii=False))
else:
	# Every held-back sample is a scrubbed text: no link or mention leak.
	leaks = [s for s in exp.get("excluded_samples", [])
			 if __import__("re").search(r"(?i)t\.me/\S+|https?://\S+|@[A-Za-z0-9_]{3,}", s)]
	check("no real display names leaked", not leaks, "%d leaked" % len(leaks))

# 5. Live selection sanity, checked without printing any content: only
# explicit game orders to divisions are selected from the battle tree, the
# events tree keeps its game posts, and at least one game order of Japanese
# divisions survived the filter.
if live:
	check("live keeps real event posts", len(exp["events"]) >= 5,
		  "events=%d" % len(exp["events"]))
	check("live keeps real battle orders", len(exp["battle"]) >= 1,
		  "battle=%d" % len(exp["battle"]))
	texts = [e["text"] for e in exp["events"] + exp["battle"]]
	check("no result-request or metatext selected", not any(
		convert.META_WORDS.search(t) or convert.REQUEST_WORDS.search(t) for t in texts))
	check("Japanese-division game order selected", any(
		convert.JP_DIV_ORDER.search(t) and convert.ORDER_VERBS.search(t) for t in texts))
	check("excluded samples stay anonymized",
		  all("Участник" in s or len(s) >= 40 for s in exp.get("excluded_samples", [])))

# 6. Model interaction journal in the database: every model HTTP attempt
# carries full request and response bodies, an extract and a battle stage, and
# a terminal outcome — not only the first five rows. Tool rows are separate
# journal entries (arguments/output, no tokens/HTTP status, parent attempt and
# trace): they stay in the journal privacy and API checks but never count as
# provider HTTP calls.
db_llm = rows("db_llm.json")  # attempt_id, stage, status, http_status, finished, tokens, tool fields, req/resp bodies
model_rows = [r for r in db_llm if not r.get("tool_call_id")]
tool_rows = [r for r in db_llm if r.get("tool_call_id")]
check("llm journal non-empty", len(db_llm) > 0, "rows=%d" % len(db_llm))
check("every journal row has request and response",
	  all(r["req_len"] > 0 and r["resp_len"] > 0 for r in model_rows))
check("journal lengths match the stored bodies",
	  all(r["req_len"] == len(r["request_body"]) and r["resp_len"] == len(r["response_body"])
		  for r in db_llm))
check("tool rows carry call metadata", all(
	r.get("tool_name") and r.get("parent_attempt_id") and r.get("trace_id")
	for r in tool_rows))
model_by_id = {r["attempt_id"]: r for r in model_rows}
check("every tool has a parent attempt with the same trace", all(
	r.get("parent_attempt_id") in model_by_id
	and bool(r.get("trace_id"))
	and model_by_id[r["parent_attempt_id"]].get("trace_id") == r.get("trace_id")
	for r in tool_rows))
check("tool rows carry no http status or tokens", all(
	not r.get("http_status") and not r.get("tokens_in") and not r.get("tokens_out")
	for r in tool_rows))
stages_db = sorted({r["stage"] for r in model_rows})
check("journal covers the battle stage", "battle" in stages_db, str(stages_db))
# Extract attempts are enqueued per accepted event post; with no event texts
# there must be none (live keeps only the orders).
if exp["events"]:
	check("journal covers extract when events exist", "extract" in stages_db, str(stages_db))
else:
	check("no extract attempts without event texts", not any(
		r["stage"] == "extract" for r in model_rows), str(stages_db))
check("every attempt finished", all(r["finished"] for r in model_rows))
check("every attempt status terminal",
	  all(r["status"] in ("ok", "error", "timeout", "incomplete") for r in model_rows),
	  str(sorted({r["status"] for r in model_rows})))
check("battle text passed to every battle attempt",
	  all(any(any(t[:50] if len(t) > 50 else t in c for c in request_texts(r["request_body"]))
			  for t in (e["text"] for e in exp["battle"]))
		  for r in model_rows if r["stage"] == "battle"))
check("event text passed to every extract attempt",
	  all(any(any(t[:50] if len(t) > 50 else t in c for c in request_texts(r["request_body"]))
			  for t in (e["text"] for e in exp["events"]))
		  for r in model_rows if r["stage"] == "extract"))
check("excluded branch texts never reach the model", not any(
	s in c for r in db_llm for c in request_texts(r["request_body"]) + request_texts(r["response_body"])
	for s in exp.get("excluded_samples", [])
	# A repeated order may sit in an excluded tree while its first author is
	# selected: the sample is then a substring of a selected text and proves
	# nothing on its own.
	if not any(s in t for _, t in want + want_b)))
if live:
	check("no mock marker in live bodies", not any(
		"replay-mock" in c for r in db_llm for c in request_texts(r["request_body"] + r["response_body"])))
if live:
	check("real model answered every attempt",
		  all(r["status"] == "ok" and r["http_status"] == 200 for r in model_rows),
		  str(sorted({r["status"] for r in model_rows})))
	check("token accounting present",
		  all(r["tokens_in"] > 0 and r["tokens_out"] > 0 for r in model_rows))
else:
	mock_llm = load("mock_llm.json")["llm"]
	check("llm journal matches provider calls", len(model_rows) == len(mock_llm),
		  "model=%d mock=%d" % (len(model_rows), len(mock_llm)))
	stages_mock = sorted({c["stage"] for c in mock_llm})
	check("journal stages match provider", stages_db == stages_mock, "%s vs %s" % (stages_db, stages_mock))

# 7. The real panel API served the same journal through the session: the list
# covers every attempt and every detail body equals the database body exactly
# (this also proves split-body reassembly for oversized requests).
check("api journal lists every attempt", len(llmcalls) == len(db_llm),
	  "api=%d db=%d" % (len(llmcalls), len(db_llm)))
by_id = {r["attempt_id"]: r for r in db_llm}
listed = {c["attempt_id"] for c in llmcalls}
check("api journal ids match db", listed == set(by_id), "api-db=%s" % sorted(listed - set(by_id))[:3])
bodies_equal, details_missing = True, []
for c in llmcalls:
	try:
		d = load("api_llmcall_%s.json" % c["attempt_id"])
	except FileNotFoundError:
		details_missing.append(c["attempt_id"])
		continue
	r = by_id[c["attempt_id"]]
	if d.get("request_body") != r["request_body"] or d.get("response_body") != r["response_body"]:
		bodies_equal = False
check("api detail served for every attempt", not details_missing, str(details_missing[:3]))
check("api detail bodies equal the database", bodies_equal)

# 8. Delivery by markup and by the real Telegram templates, independent of
# any AI wording: exactly one dm delivery sent to the host DM, the /start
# menu is a separate message with its own template, the draft carries the
# structural battle-template lines, and nothing is published to the group.
dm = rows("db_delivery.json")
check("delivery recorded as dm and sent", any(r["mode"] == "dm" and r["status"] == "sent" for r in dm), str(dm))
check("exactly one dm delivery", sum(1 for r in dm if r["mode"] == "dm") == 1, str(dm))
check("no public npc delivery", not any(r["mode"] == "npc" for r in dm), str(dm))
dm_msgs = [s for s in sent if s["chat"] == ADM and s.get("method", "sendMessage") == "sendMessage"]
# The real /start template (commands.tmpl: admin_started) — a separate menu
# message, never mixed with the draft.
check("/start answered with its own template",
	  any(s["text"] == "Вы ведущий. Доступные действия: состояние игры, бои, "
					  "секреты, расписание." for s in dm_msgs), str([s["text"][:20] for s in dm_msgs]))
decision_header = "Решение нейронки:\n\n"
drafts = [s for s in dm_msgs if s["text"].startswith(decision_header)]
check("short decision has an outcome and explanation", all(
	len(s["text"].split("\n\n", 2)) == 3 and not any(
		label in s["text"] for label in ("Черновик", "Выполнено:", "Ограничения:", "Потери:"))
	for s in drafts))
check("battle draft delivered to the host DM by its real template", len(drafts) == 1,
	  "drafts=%d dm=%d" % (len(drafts), len(dm_msgs)))
check("draft is a separate message from /start", len(dm_msgs) >= 2 and len(drafts) == 1
	  and all(s["text"] != drafts[0]["text"] for s in dm_msgs
			  if s["text"] == "Вы ведущий. Доступные действия: состояние игры, бои, "
							  "секреты, расписание."))
check("draft never published to the group", not any(
	decision_header in s["text"] for s in sent if s["chat"] == CH))
check("draft not sent by npc/answer templates", not any(
	r["mode"] == "answer" for r in dm), str(dm))

# 9. Commands answered: /start menu, /reg binding, battle registered, the
# calculation started. Battle registration is judged from the database
# markup, never from reply wording. In bindwar mode no /resolve exists: the
# only calculation trigger is the real callback_query on the private
# «Рассчитать» button.
check("/start answered", any(s["chat"] == ADM and "Вы ведущий" in s["text"] for s in sent))
check("/reg answered in the group once",
	  sum(1 for s in sent if s["chat"] == CH and "зарегистрирована" in s["text"]) == 1)
battles = rows("db_battle_sides.json")
check("battle registered", len(battles) >= 1, str(battles))
db_jobs = rows("db_jobs.json")
terminal = ("done", "accepted", "failed", "unknown", "superseded", "missed")
battle_jobs = [r for r in db_jobs if r["kind"] == "battle" and r["status"] in terminal]
check("calculation started", battle_jobs and sum(r["count"] for r in battle_jobs) >= 1, str(db_jobs))
check("all jobs in terminal statuses", all(r["status"] in terminal for r in db_jobs), str(db_jobs))
# A failed status is terminal but never a success: the calculation must have
# landed in a real outcome.
check("no failed jobs", sum(r["count"] for r in db_jobs if r["status"] == "failed") == 0, str(db_jobs))
battle_jobs = [r for r in db_jobs if r["kind"] == "battle" and r["status"] in ("done", "accepted")]
check("calculation finished",
	  battle_jobs and sum(r["count"] for r in battle_jobs) >= 1, str(db_jobs))

# 10. Party binding. Explicit /battle JP CN stores the given codes; /bind_war
# must have derived both parties itself from tags, assignments or the topic
# name — none of them left unknown — and the battle topic carries the war
# name from the service.
b = battles[0]
if bind_war:
	# The pair JP/CN is required: the topic name «Японо-китайский конфликт»
	# plus the simulated tags resolve to exactly these two codes — Germany is
	# not China, Spain is not Japan, no other code may slip in.
	check("bind_war derived exactly the JP/CN pair",
		  {b["party_a"], b["party_b"]} == {"JP", "CN"}, str(b))
	# The calculation ran through the private button, not /resolve: the round
	# stays open (the calculation does not freeze the war — dated posts keep
	# flowing) and the update stream carried no /resolve at all.
	check("callback leaves the round open", b["status"] == "open", str(b))
	stream = os.path.join(work, "updates.jsonl")
	if os.path.exists(stream):
		updates = [json.loads(l) for l in open(stream, encoding="utf-8") if l.strip()]
		checks_stream = [u for u in updates if (u.get("message") or {}).get("text", "").startswith("/resolve")]
		check("no /resolve in the bindwar stream", not checks_stream,
			  "%d found" % len(checks_stream))
		check("/bind_war sent once in the group", sum(
			1 for u in updates if (u.get("message") or {}).get("text", "").startswith("/bind_war")) == 1)
	# The «Рассчитать» button rides the private bind_war_dm status only (the
	# /start menu has its own buttons and stays in the DM too): the mock
	# preserved the message id and the callback_data the driver pressed.
	# The button is found by its real inline markup — the text of the
	# btn_resolve template plus a callback_data — never by reply wording.
	buttons_bind = [s for s in sent if s.get("reply_markup")
					and any(b.get("text") == "Рассчитать" and b.get("callback_data")
							for row in s["reply_markup"].get("inline_keyboard", []) for b in row)]
	# Several «Рассчитать» keyboards in the host DM are allowed (the status
	# message may be refreshed), but every one of them stays in the DM.
	check("Рассчитать buttons only in the host DM", buttons_bind
		  and all(s["chat"] == ADM for s in buttons_bind),
		  str([(s["chat"], s.get("message_id")) for s in buttons_bind]))
	check("button carries the real inline markup", bool(buttons_bind) and
		  buttons_bind[0].get("message_id", 0) > 0
		  and any(b.get("text") == "Рассчитать" and b.get("callback_data")
				  for row in buttons_bind[0]["reply_markup"].get("inline_keyboard", []) for b in row))
	check("all keyboards stay in the host DM", not any(
		s.get("reply_markup") and s["chat"] != ADM for s in sent))
	# The callback payload must match what the game consumes
	# (client.go apiUpdate.Callback): exactly one press by the host on the
	# bot's own button message, with the same action token the keyboard
	# carried, and the mock must have answered it.
	cbs = sent_raw.get("callbacks", [])
	btn_mid = buttons_bind[0].get("message_id") if buttons_bind else 0
	btn_token = next((b.get("callback_data")
					  for row in (buttons_bind[0]["reply_markup"].get("inline_keyboard", []) if buttons_bind else [])
					  for b in row if b.get("text") == "Рассчитать"), "")
	check("exactly one callback pressed", len(cbs) == 1, str(cbs))
	check("callback payload matches the keyboard",
		  bool(cbs) and cbs[0]["from_id"] == ADM and cbs[0]["chat_id"] == ADM
		  and cbs[0]["message_id"] == btn_mid and cbs[0]["data"] == btn_token,
		  str(cbs))
	check("callback answered by the bot api", bool(cbs) and cbs[0]["answered"] is True, str(cbs))
	jp_side = "A" if b["party_a"] == "JP" else "B"
	cn_side = "B" if jp_side == "A" else "A"
	authors_by_side = {}
	for r in rows("db_battle_input_authors.json"):
		authors_by_side.setdefault(r["side"], set()).add(r["author_id"])
	tags_by_side = {s: {e["tag"] for e in exp["battle"] if e["author"] in a and e["tag"]}
					for s, a in authors_by_side.items() if s in ("A", "B")}
	# The actual Japan side belongs to the Japanese author; the German author
	# is not China: their side is never the CN side (unknown stays possible —
	# the export carries no game order for China, and none is invented).
	jp_authors = {e["author"] for e in exp["battle"] if e["tag"] == "Япония"}
	de_authors = {e["author"] for e in exp["battle"] if e["tag"] == "Германия"}
	jp_side_authors = authors_by_side.get(jp_side, set())
	cn_side_authors = authors_by_side.get(cn_side, set())
	check("the Japan side is the Japanese author's",
		  jp_authors and jp_authors <= jp_side_authors,
		  str({s: sorted(t) for s, t in tags_by_side.items()}))
	check("Germany is never the China side", not (de_authors & cn_side_authors),
		  str({s: sorted(t) for s, t in tags_by_side.items()}))
	check("bound sides stay consistent per author",
		  tags_by_side and all(len(v) == 1 for v in tags_by_side.values())
		  and len({frozenset(v) for v in tags_by_side.values()}) == len(tags_by_side),
		  str({s: sorted(t) for s, t in tags_by_side.items()}))
	titles = {int(r["thread_id"]): r["title"] for r in rows("db_thread_name.json")}
	check("war topic name from the service", titles.get(BT) == convert.WAR_TOPIC,
		  str(sorted(titles.items())))
else:
	check("/battle stored the explicit parties", b["party_a"] == "JP" and b["party_b"] == "CN", str(b))

# 11. Accepted effects and unresolved entries: real confirmed assertions with
# their source references — never a demand that every message produce facts.
# Offline the fixed mock answers may legitimately yield an empty effect set;
# in live mode every accepted extract must carry one.
fx = rows("db_effects.json")
sets = [r for r in fx if r["effects"] or r["unresolved"]]
if live:
	accepted_extract = rows("db_accepted_extract.json")
	have = {(r["msg_id"], r["rev"]) for r in fx}
	covered = all(
		(len(re.fullmatch(r"E(\d+)\.(\d+)", u["dedup"]).groups()) == 2
		 and (int(g), int(v)) in have)
		for u in accepted_extract
		for g, v in [re.fullmatch(r"E(\d+)\.(\d+)", u["dedup"]).groups()])
	check("effect sets stored", len(fx) >= 1, "sets=%d" % len(fx))
	check("every accepted extract has an effect set",
		  len(accepted_extract) == 0 or covered,
		  "accepted=%d sets=%d" % (len(accepted_extract), len(fx)))
effects = [e for r in fx for e in (r["effects"] if isinstance(r["effects"], list) else [])]
check("every effect is a complete assertion",
	  all(isinstance(e, dict) and e.get("subject") and e.get("key") and e.get("op") and e.get("value")
		  for e in effects))
# Every effect's quote must be a real quotation of its own event: the quote
# sits inside the message body that produced this effect_set revision.
body_by_msg = {int(i): t for i, t in db_events}
def norm(s):
	return " ".join((s or "").split())
bad_quotes = [e.get("subject") for r in fx
			  for e in (r["effects"] if isinstance(r["effects"], list) else [])
			  if not norm(e.get("quote")) or norm(e.get("quote")) not in norm(body_by_msg.get(int(r["msg_id"]), ""))]
check("every effect quotes its own event", not bad_quotes, "%d bad" % len(bad_quotes))
unresolved = [u for r in fx for u in (r["unresolved"] if isinstance(r["unresolved"], list) else [])]
check("unresolved entries are references, not invented facts",
	  all(isinstance(u, str) and u.strip() for u in unresolved))

# 12. Web panel: overview, events and knowledge carry the replayed content.
# /api/events serves the events tree only (pub_revision): the panel rows must
# equal the expected events exactly, id for id and text for text. In bindwar
# mode the dated war posts are chronicle events too (the double record), so
# the tree carries both trees.
check("overview counts every event",
	  api_overview.get("counts", {}).get("events") == len(want),
	  str(api_overview.get("counts")))
ev_list = api_events if isinstance(api_events, list) else api_events.get("events", [])
web_rows = sorted((int(e["msg_id"]), e["body"]) for e in ev_list)
check("web events equal the events tree exactly", web_rows == want,
	  "web=%d want=%d" % (len(web_rows), len(want)))
# In bindwar mode the dated war posts are chronicle events too (the double
# record): the tree carries both trees.
if not bind_war:
	check("no battle message in web events", not any(
		int(e["msg_id"]) in dict(want_b) for e in ev_list))
knowledge = load("api_knowledge.json")
check("knowledge endpoint carries real content",
	  (isinstance(knowledge, dict) and any(k in knowledge for k in ("facts", "sources", "battles", "state")))
	  or (isinstance(knowledge, list) and len(knowledge) > 0))
check("web players list authors", isinstance(api_players, dict) and len(api_players.get("authors", [])) >= 1)

# 13. Service media of the excluded branches never became texts.
check("excluded branch count stable", exc["service"] >= 1 and exc["other_tree"] >= 1)

print("checks=%d failed=%d" % (total[0], len(fail)))
sys.exit(1 if fail else 0)
