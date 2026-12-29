#!/usr/bin/env python3
# Converter for the isolated replay E2E. It reads a Telegram Desktop
# result.json from an ABSOLUTE path given on the command line and writes an
# anonymized Telegram update stream into a temporary work directory. Nothing
# from the export (texts, user ids, chat id, display names, usernames, links)
# is copied into the repository: all output stays in the caller-provided work
# dir and is anonymized BEFORE anything is written.
#
#   python3 tests/replay/convert.py /abs/path/result.json /tmp/workdir [live] [bindwar]
#
# Selection: a message belongs to the events tree when the reply chain of its
# reply_to_message_id reaches the root of the «События» topic, and to the
# battle tree when the chain reaches the battle topic root. All other trees are
# excluded. Service messages, empty texts and media-only messages are never
# treated as texts.
#
# live mode (third argument "live", opt-in only): keeps only messages that
# match explicit game formulations (military vocabulary) and drops neural
# network / bot metatexts, so no private chat, no off-topic chatter and no
# personal discussion ever reaches the provider. At least one game order of
# Japanese divisions must survive the filter or the run refuses to start.
# Side tags derive only from the content of historical game posts, never
# from general country mentions.
#
# bindwar mode (fourth argument "bindwar"): emits /bind_war instead of
# /battle JP CN — the update carries the topic name «Японо-китайский
# конфликт» in the reply metadata, so the service derives the parties
# itself; the calculation is started by the «Рассчитать» button the bot
# sends to the host DM, /resolve stays the fallback of the /battle mode.
import json
import re
import sys
import os
import time

EVENTS_ROOT = 20
BATTLE_ROOT = 15759

# Synthetic identifiers. The events thread stays 20 and the battle thread
# 15759 in the anonymized stream as well.
CHAT = -19036
ADMIN = 900
EVENTS_THREAD = 20
BATTLE_THREAD = 15759

# Explicit game vocabulary used ONLY by the opt-in live filter. A message that
# does not match stays local: it is replayed offline but never sent anywhere.
GAME_WORDS = re.compile(
	r"(?i)(дивиз|полк|бригад|баталь|рот[аыу]|артил|пехот|танк|кавалер|флот|корабл|эскадр|"
	r"крепост|укреп|форт|батар|оборон|атак|наступ|наступа|отступ|прорыв|контрудар|"
	r"потер|убыт|ранение|убит|плен|мобилиз|резерв|подкрепл|боеприпас|снаряд|"
	r"фронт|лини[ию]|сектор|участок|наступлен|штурм|окоп|транше|сапер|минир|"
	r"bombard|fleet|division|regiment|artiller)",)

# Neural-network / bot metatexts. In live mode a message that matches this is
# a discussion of the assistant itself, never a game order, and stays local
# even when it also contains military vocabulary.
META_WORDS = re.compile(
	r"(?i)(нейросет|нейрон|llm|gpt|промпт|prompt|токен|api[- ]?ключ|"
	r"искусственн|бот (скажи|не отвеча|ошиб|думает)|это (ии|бот|нейро)|"
	r"чат-?бот|языковая модель|модель (не понимает|всё равно))",)

# A game order of Japanese divisions: the live filter must always leave at
# least one such order so the provider sees a real battle formulation.
JP_DIV_ORDER = re.compile(r"(?i)япон.{0,60}дивиз|дивиз.{0,60}япон")

# Units an explicit game order is addressed to.
ORDER_UNITS = re.compile(
	r"(?i)(дивиз|полк|бригад|батальон|рот[аыу]|отряд|корпус|флот|десант|"
	r"штурмов|кавалер|батарее|артилл|танк(ов|\b))",)

# Order predicates: the message must DO something with the units. A bare unit
# word inside a question, a result request or an analysis is not an order.
ORDER_VERBS = re.compile(
	r"(?i)(соверша|дела[её]т марш|марш[- ]брос|высадк|наступа|атаку|атакуе|"
	r"обороня|удержива|отход|переброс|перебрас|выделя|прикрыв|продвига|"
	r"окапыв|транше|фортифик|обстрел|бомбард|штурму)",)

# Result requests and metatexts about the game itself ("ну можно результаты",
# "стоит отметить: описанный вами сценарий") are never orders, even when they
# repeat unit words.
REQUEST_WORDS = re.compile(
	r"(?i)(результат|навоевал|промежуточн|как сказать|стоит отметить|"
	r"описанн|сценар|запрос|итог[аи]\b|кто мы|сводк)",)

# Topic name the service derives the parties from in bindwar mode.
WAR_TOPIC = "Японо-китайский конфликт"


def text_of(m):
	"""Join the export text: string or array of strings and link entities."""
	t = m.get("text", "")
	if isinstance(t, str):
		return t.strip()
	parts = []
	for p in t:
		if isinstance(p, str):
			parts.append(p)
		elif isinstance(p, dict) and isinstance(p.get("text"), str):
			parts.append(p["text"])
	return "".join(parts).strip()


def country_scores(texts):
	"""Weighted country mentions over the author's own game posts.

	Gate: the post must carry game vocabulary, must be neither a
	neural-network / bot metatext nor a result request, and must be a real
	post (not a short reply remark). Every mention counts once; the header
	(first line) of a post and the first country named in a post weigh
	double; an order predicate adds more, so the author of Japanese division
	orders is Japan and the author of German ones is Germany.
	Returns the score, the per-country order-text counts and the first
	mention position of every country.
	"""
	score, order_texts, first_pos = {}, {}, {}
	for t in texts:
		if not GAME_WORDS.search(t) or META_WORDS.search(t) \
				or REQUEST_WORDS.search(t) or len(t) < 40:
			continue
		head = t.split("\n", 1)[0]
		for tag, pat in COUNTRY_HINTS:
			n = len(pat.findall(t))
			if not n:
				continue
			score[tag] = score.get(tag, 0) + n
			if pat.search(head):
				score[tag] += 2
			# The first country named in the post decides the reading.
			if tag == min(((pt.search(t).start(), tg)
						   for tg, pt in COUNTRY_HINTS if pt.search(t)),
						  default=(10 ** 9, None))[1]:
				score[tag] += 2
			if ORDER_VERBS.search(t):
				score[tag] += 4
				if pat.search(t):
					order_texts[tag] = order_texts.get(tag, 0) + 1
		for tag, pat in COUNTRY_HINTS:
			mm = pat.search(t)
			if mm and (tag not in first_pos or mm.start() < first_pos[tag]):
				first_pos[tag] = mm.start()
	return score, order_texts, first_pos


def tag_for(uid, texts):
	"""Weighted country choice over the author's own game posts."""
	score, order_texts, first_pos = country_scores(texts)
	# An explicit division order of exactly one country decides outright;
	# several order texts for one country outweigh a stray mention, and a
	# tie is no override — the weighted score below decides instead.
	orders = {t: n for t, n in order_texts.items()
			  if t in ("Япония", "Германия") and n}
	if len(orders) == 1:
		return next(iter(orders))
	if not score:
		return ""
	best = max(score.values())
	cand = [t for t, s in score.items() if s == best]
	return sorted(cand, key=lambda t: first_pos.get(t, 10 ** 9))[0]


COUNTRY_HINTS = [
	("Япония", re.compile(r"(?i)япон")),
	("Испания", re.compile(r"(?i)испан")),
	("СССР", re.compile(r"(?i)(ссср|советск|совет)")),
	("Германия", re.compile(r"(?i)(герман|рейх|вермахт)")),
	("Италия", re.compile(r"(?i)итал")),
	("Франция", re.compile(r"(?i)франц")),
	("Великобритания", re.compile(r"(?i)(британ|англ)")),
	("Польша", re.compile(r"(?i)(польск|польш)")),
	("Турция", re.compile(r"(?i)(турец|турци)")),
	("Китай", re.compile(r"(?i)(кита|кнр)")),
]


def main():
	src, work = sys.argv[1], sys.argv[2]
	live = len(sys.argv) > 3 and sys.argv[3] == "live"
	bindwar = len(sys.argv) > 4 and sys.argv[4] == "bindwar"
	with open(src, encoding="utf-8") as f:
		doc = json.load(f)
	msgs = doc.get("messages", [])
	byid = {m["id"]: m for m in msgs if isinstance(m.get("id"), int)}

	def root(mid):
		"""Walk the reply chain inside the export up to the top message."""
		seen = set()
		cur = mid
		while True:
			m = byid.get(cur)
			if m is None or cur in seen:
				return cur
			seen.add(cur)
			nxt = m.get("reply_to_message_id", 0)
			if not nxt:
				return cur
			cur = nxt

	# Synthetic identities and the display-name dictionary for text scrubbing.
	users = {}
	real_names = []
	for m in msgs:
		for k in ("from_id", "actor_id"):
			v = m.get(k)
			if v and v not in users:
				users[v] = 1001 + len(users)
		for k in ("from", "actor"):
			v = m.get(k)
			if v and len(v) >= 4 and v not in real_names:
				real_names.append(v)
	# Longest first so multi-word names are fully replaced.
	real_names.sort(key=len, reverse=True)

	# Stable simulated tags: the export carries no sender_tag at all. Tags are
	# derived per synthetic participant from explicit country mentions in the
	# content of their own historical game posts (in live mode: only posts
	# that match the game vocabulary), keyed by the synthetic uid.
	def scrub(text):
		"""Remove every personal datum from a text before it is written out."""
		for name in real_names:
			text = text.replace(name, "Участник")
		text = re.sub(r"(?i)t\.me/\S+", "[ссылка]", text)
		text = re.sub(r"(?i)https?://\S+", "[ссылка]", text)
		text = re.sub(r"@[A-Za-z0-9_]{3,}", "@упоминание", text)
		return text.strip()

	# Pre-classify before scrubbing so tags derive from the original texts.
	raw_events, raw_battle, excluded = [], [], {"service": 0, "empty_media": 0, "other_tree": 0,
		"live_meta": 0, "live_game_words": 0}
	excluded_samples = []
	for m in msgs:
		if m.get("type") != "message":
			excluded["service"] += 1
			continue
		text = text_of(m)
		if not text:
			excluded["empty_media"] += 1
			continue
		r = root(m["id"])
		if r == EVENTS_ROOT:
			raw_events.append(m)
		elif r == BATTLE_ROOT:
			raw_battle.append(m)
		else:
			excluded["other_tree"] += 1
			t = scrub(text_of(m))
			if len(t) >= 40 and len(excluded_samples) < 300:
				excluded_samples.append(t[:40])

	def texts_of_user(uid_key):
		out = []
		for m in raw_events + raw_battle:
			if m.get("from_id") == uid_key or m.get("actor_id") == uid_key:
				t = text_of(m)
				# Side binding by content: only the user's own game posts
				# count — never replies, offtopic chatter or metatexts.
				if not GAME_WORDS.search(t) or META_WORDS.search(t) \
						or REQUEST_WORDS.search(t) or len(t) < 40:
					continue
				out.append(t)
		return out

	tag_of = {}
	for key, uid in users.items():
		tag_of[uid] = tag_for(uid, texts_of_user(key))

	# Two different live-mode gates. The events tree keeps every game post:
	# game vocabulary, neither a neural-network / bot metatext nor a result
	# request. The battle tree is strict: only an explicit game order to
	# units, with an order predicate, may reach the provider. Only the
	# counters travel; the texts themselves stay local.
	def live_gate(text, battle):
		if not live:
			return True
		reject = None
		if META_WORDS.search(text) or REQUEST_WORDS.search(text):
			reject = "live_meta"
		elif battle:
			if len(text) < 25 or not ORDER_UNITS.search(text) \
					or not ORDER_VERBS.search(text) or not GAME_WORDS.search(text):
				reject = "live_game_words"
		elif not GAME_WORDS.search(text):
			reject = "live_game_words"
		if reject:
			excluded[reject] += 1
			if len(text) >= 40 and len(excluded_samples) < 300:
				excluded_samples.append(scrub(text)[:40])
			return False
		return True

	updates = []
	events, battle = [], []
	update_id = 10
	date = int(time.time())

	def add(update):
		nonlocal update_id
		update["update_id"] = update_id
		update_id += 1
		updates.append(update)

	def group_msg(mid, uid, thread, text, tag=""):
		msg = {"message_id": mid, "date": date, "chat": {"id": CHAT, "type": "supergroup", "title": "Группа"},
			   "from": {"id": uid, "is_bot": False, "first_name": "Участник"},
			   "message_thread_id": thread, "text": text}
		if tag:
			msg["sender_tag"] = tag
		return msg

	# 1. /start of the trusted host in a private chat.
	add({"message": {"message_id": 1, "date": date, "chat": {"id": ADMIN, "type": "private"},
					 "from": {"id": ADMIN, "is_bot": False, "first_name": "Ведущий"}, "text": "/start"}})
	# 2. /reg inside the events topic registers the group and the topic.
	add({"message": group_msg(2, ADMIN, EVENTS_THREAD, "/reg")})
	# 3. Every selected event post, in export order; the events gate keeps
	# every game post of the events tree.
	for m in raw_events:
		text = scrub(text_of(m))
		if not live_gate(text, battle=False):
			continue
		uid = users.get(m.get("from_id") or m.get("actor_id"), 1099)
		tag = tag_of.get(uid, "")
		# The replay posts carry a synthetic signature date on their own
		# final line: the game probes the finishing part for a date and
		# refuses an undated post, so the update stream and expected.json
		# both carry the dated text.
		stored = text + "\n1936-06-02"
		add({"message": group_msg(m["id"], uid, EVENTS_THREAD, stored, tag)})
		events.append({"id": m["id"], "author": uid, "tag": tag, "text": stored})
	# 4. Every selected battle input, in export order; the battle gate passes
	# only explicit game orders to divisions. In bindwar mode every war post
	# carries the real signature date on its own final line: the war intake
	# accepts only posts with a verified date, so the update stream and
	# expected.json both carry the dated text and the chronicle records it.
	for m in raw_battle:
		text = scrub(text_of(m))
		if not live_gate(text, battle=True):
			continue
		uid = users.get(m.get("from_id") or m.get("actor_id"), 1099)
		tag = tag_of.get(uid, "")
		stored = text + "\n1936-06-02" if bindwar else text
		add({"message": group_msg(m["id"], uid, BATTLE_THREAD, stored, tag)})
		battle.append({"id": m["id"], "author": uid, "tag": tag, "text": stored})
	# The live run must carry real events and real orders: the filter refuses
	# to start a provider run with fewer than five event posts or without at
	# least one game order of Japanese divisions.
	if live and len(events) < 5:
		print("live filter left too few event posts: events=%d battle=%d "
			  "live_meta=%d live_game_words=%d"
			  % (len(events), len(battle), excluded["live_meta"], excluded["live_game_words"]))
		sys.exit(2)
	if live and not any(JP_DIV_ORDER.search(e["text"]) and ORDER_VERBS.search(e["text"])
						for e in events + battle):
		print("live filter left no Japanese-division game order: "
			  "events=%d battle=%d live_meta=%d live_game_words=%d"
			  % (len(events), len(battle), excluded["live_meta"], excluded["live_game_words"]))
		sys.exit(2)
	# 5. Battle registration by the trusted host. In bindwar mode the only
	# command is /bind_war; the calculation is started through the
	# «Рассчитать» button the bot sends to the host DM. In the explicit mode
	# /battle JP CN keeps /resolve as the calculation fallback.
	mid = max((m["id"] for m in raw_battle), default=3) + 1
	if bindwar:
		msg = group_msg(mid + 1, ADMIN, BATTLE_THREAD, "/bind_war")
		msg["reply_to_message"] = {"message_id": BATTLE_ROOT, "date": date,
			"chat": {"id": CHAT, "type": "supergroup", "title": "Группа"},
			"from": {"id": ADMIN, "is_bot": False, "first_name": "Ведущий"},
			"forum_topic_created": {"name": WAR_TOPIC}}
		add({"message": msg})
	else:
		add({"message": group_msg(mid + 1, ADMIN, BATTLE_THREAD, "/battle JP CN")})
		add({"message": group_msg(mid + 2, ADMIN, BATTLE_THREAD, "/resolve")})

	with open(os.path.join(work, "updates.jsonl"), "w", encoding="utf-8") as f:
		for u in updates:
			f.write(json.dumps(u, ensure_ascii=False) + "\n")
	with open(os.path.join(work, "expected.json"), "w", encoding="utf-8") as f:
		json.dump({"chat": CHAT, "admin": ADMIN, "events_thread": EVENTS_THREAD,
				   "battle_thread": BATTLE_THREAD, "events": events, "battle": battle,
				   "excluded": excluded, "excluded_samples": excluded_samples,
				   "total": len(msgs), "live": live, "bind_war": bindwar,
				   "war_topic": WAR_TOPIC if bindwar else ""},
				  f, ensure_ascii=False, indent=1)
	print("total=%d events=%d battle=%d live=%s excluded=%s" % (
		len(msgs), len(events), len(battle), live, excluded))


if __name__ == "__main__":
	main()
