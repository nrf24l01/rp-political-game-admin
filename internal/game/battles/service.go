package battles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

type Row = postgres.BattleRow

var (
	ErrRoundFrozen   = errors.New("round_frozen")
	ErrSideConflict  = errors.New("side_conflict")
	ErrPartiesNeeded = errors.New("parties_needed")
)

// AutoParties decides the two sides of a battle topic from the actual
// topic title only: the dictionary, the adjectival stems and the stored
// catalog titles and aliases (single words and multi-word phrases) feed
// the recognition, and only two distinct unambiguously recognized
// countries bind — in the order of mention. Authors, their tags and
// assignments never decide the sides; they only help the input
// distribution. Anything less or more than two countries, and an
// ambiguous title, refuses to bind: the host picks the sides in the
// wizard.
func (s *Service) AutoParties(ctx context.Context, tx pgx.Tx, thread int64, title string) (a, b string, ok bool, err error) {
	codes := s.titleParties(ctx, tx, title)
	if len(codes) == 2 {
		return codes[0], codes[1], true, nil
	}
	return "", "", false, nil
}

// titleParties resolves the country codes mentioned in the actual topic
// title, in the order of mention (sorted by the first position of every
// mention). Multi-word catalog titles and aliases are matched as phrases
// with word boundaries (longest first) and are never re-parsed as their
// separate words; single tokens run through the dictionary, the modern-
// Russia preference (RU when the catalog knows RU, otherwise SU, a direct
// «СССР» always SU), the adjectival stems and the exact catalog lookup
// (an ambiguous catalog hit contributes nothing).
func (s *Service) titleParties(ctx context.Context, tx pgx.Tx, title string) []string {
	type hit struct {
		pos  int
		code string
	}
	var hits []hit
	seen := map[string]bool{}
	add := func(pos int, code string) {
		if code == "" || seen[code] {
			return
		}
		seen[code] = true
		hits = append(hits, hit{pos, code})
	}
	// Multi-word phrases of the catalog first, longest first. Their rune
	// ranges are remembered: a phrase mention is never re-parsed token by
	// token («Новая Россия» never additionally counts as «Россия»).
	knownCodes := map[string]bool{}
	haveCatalog := false
	type phraseRange struct{ start, end int }
	var ranges []phraseRange
	phrases := map[string][]string{}
	if names, err := s.Repo.CatalogNames(ctx, tx); err == nil {
		haveCatalog = true
		for _, n := range names {
			knownCodes[n.Code] = true
			ph := strings.ToLower(strings.TrimSpace(n.Name))
			if strings.Contains(ph, " ") {
				phrases[ph] = append(phrases[ph], n.Code)
			}
		}
	}
	known := func(code string) bool { return knownCodes[code] }
	if !haveCatalog {
		known = nil
	}
	if len(phrases) > 0 {
		keys := make([]string, 0, len(phrases))
		for ph := range phrases {
			keys = append(keys, ph)
		}
		sort.SliceStable(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
		lower := []rune(strings.ToLower(title))
		for _, ph := range keys {
			if len(phrases[ph]) != 1 {
				continue
			}
			if pos, ok := wordIndex(lower, []rune(ph)); ok {
				add(pos, phrases[ph][0])
				ranges = append(ranges, phraseRange{pos, pos + len([]rune(ph))})
			}
		}
	}
	// Token pass: one mention position per token part. All positions are
	// rune offsets: the byte spans are converted once, so a Cyrillic title
	// mixes the multi-word and the token pass consistently. A part covered
	// by a phrase mention is skipped: the phrase already counted.
	for _, tok := range titleSpans(title) {
		runeStart := utf8.RuneCountInString(title[:tok.start])
		for _, part := range strings.Split(tok.text, "-") {
			if part == "" {
				continue
			}
			partStart := runeStart + utf8.RuneCountInString(tok.text[:strings.Index(tok.text, part)])
			partEnd := partStart + utf8.RuneCountInString(part)
			covered := false
			for _, r := range ranges {
				if partStart < r.end && r.start < partEnd {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			// The contextual RU-or-SU choice first: a title mention of
			// «Россия»/«русско-» follows the catalog; the plain RU of the
			// dictionary stays for the out-of-title resolvers.
			if code, ok := russiaMention(part, known); ok {
				add(partStart, code)
				continue
			}
			if code, ok := DictionaryCountry(part); ok {
				add(partStart, code)
				continue
			}
			lower := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "@"))
			matched := false
			for stem := lower; len(stem) >= 4; stem = stem[:len(stem)-1] {
				if code, ok := countryStem[stem]; ok {
					add(partStart, code)
					matched = true
					break
				}
			}
			if matched || lower == "" {
				continue
			}
			// Catalog titles and aliases: an exact, unambiguous match only.
			if code, err := s.Repo.TitleByTag(ctx, tx, part); err == nil && code != "" {
				add(partStart, code)
			}
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].pos < hits[j].pos })
	codes := make([]string, 0, len(hits))
	for _, h := range hits {
		codes = append(codes, h.code)
	}
	return codes
}

// Service owns battle branches, inputs and round lifecycle.
type Service struct {
	Repo     *postgres.Repo
	Scenario domain.Scenario
	Jobs     *jobs.Service
}

func (s *Service) Battle(ctx context.Context, tx pgx.Tx, thread int64) (*Row, error) {
	b, err := s.Repo.BattleByThread(ctx, tx, thread)
	return &b, err
}

// registerThread binds a forum thread to a battle without touching its buffered messages.
func (s *Service) RegisterThread(ctx context.Context, tx pgx.Tx, thread int64, partyA, partyB string) (*Row, error) {
	if b, err := s.Battle(ctx, tx, thread); err == nil {
		return b, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	no, err := s.Repo.NextBattleNo(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := s.Repo.InsertBattle(ctx, tx, thread, 1, no, partyA, partyB, "open"); err != nil {
		return nil, err
	}
	metrics.BattleRounds.WithLabelValues("opened").Inc()
	audit.Battle(no, 1, thread, "opened", "open", partyA, partyB, 0)
	return s.Battle(ctx, tx, thread)
}

func (s *Service) AppendInput(ctx context.Context, tx pgx.Tx, thread, msg, user int64, side, body string, sent time.Time, edited *time.Time, update int64, trusted bool, historicalTag string) error {
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return err
	}
	if b.Status != "open" {
		return ErrRoundFrozen
	}
	// A non-empty incoming side is the command or label the host typed
	// (/a, /b or a trusted [A]/[B]): only it makes the stored side
	// explicit.
	marked := side != ""
	if side == "" && historicalTag != "" {
		// The historical tag of the message itself decides the side: a
		// current getChatMember hint is never substituted into history.
		if code, err := s.Repo.TitleByTag(ctx, tx, strings.TrimPrefix(strings.TrimSpace(historicalTag), "@")); err == nil && code != "" {
			switch code {
			case b.PartyA:
				side = "A"
			case b.PartyB:
				side = "B"
			}
		}
	}
	if side == "" {
		if country, err := s.Repo.PlayerCountryCode(ctx, tx, user); err == nil && country != "" {
			switch country {
			case b.PartyA:
				side = "A"
			case b.PartyB:
				side = "B"
			}
		}
	}
	// An explicit side label is the host's marking. A player never commands
	// the opposite side: when the author is really assigned to one side, an
	// A/B label for the other one is refused outright.
	if marked && !trusted {
		if country, err := s.Repo.PlayerCountryCode(ctx, tx, user); err == nil && country != "" {
			other := b.PartyB
			if side == "B" {
				other = b.PartyA
			}
			if country == other {
				return ErrSideConflict
			}
		}
	}
	if side == "" {
		side = "unknown"
	}
	// The host's own side decision is explicit: a command or trusted label
	// (/a, /b, [A]/[B]) the host actually typed. A side resolved
	// automatically (the assignment or the historical tag) is never
	// explicit, even for a host. Side=admin (the admin's own вводная) is
	// explicit by nature.
	explicit := side == "admin" || (marked && trusted && side != "unknown")
	rev, err := s.Repo.NextBattleInputRev(ctx, tx, thread, b.Round, msg)
	if err != nil {
		return err
	}
	st, err := s.Repo.State(ctx, tx)
	if err != nil {
		return err
	}
	err = s.Repo.InsertBattlePartFull(ctx, tx, thread, b.Round, msg, rev, st.Chat, 0, side, body, sent, edited, update, user, historicalTag, explicit)
	if err == nil {
		audit.BattleInput(thread, int64(b.Round), msg, rev, user, side, edited != nil)
	}
	return err
}

// RedistributeRound re-sides the inputs of the current open round after a
// side change: the previously auto-distributed sides are returned to
// «unknown» and reassigned together with the still-unknown inputs through
// the real assignments and the historical tags. The host's explicit
// markings (trusted label, /a or /b, admin вводная) and side=admin are
// preserved; frozen and past rounds are never touched.
func (s *Service) RedistributeRound(ctx context.Context, tx pgx.Tx, thread int64) (int, error) {
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return 0, err
	}
	if b.Status != "open" || b.PartyA == "" || b.PartyB == "" {
		return 0, nil
	}
	if _, err := s.Repo.ResetAutoSides(ctx, tx, thread); err != nil {
		return 0, err
	}
	return s.RedistributeUnknown(ctx, tx, thread)
}

// RedistributeUnknown reassigns the stored unknown inputs of a battle to
// the decided sides: first through the real player assignment of their
// authors, then through the historical sender tags they arrived with (the
// stored tag is never overwritten by a current hint). Undecided sides
// redistribute nothing.
func (s *Service) RedistributeUnknown(ctx context.Context, tx pgx.Tx, thread int64) (int, error) {
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return 0, err
	}
	if b.PartyA == "" || b.PartyB == "" {
		return 0, nil
	}
	assigned, err := s.Repo.RedistributeUnknown(ctx, tx, thread, b.PartyA, b.PartyB)
	if err != nil {
		return 0, err
	}
	n := int(assigned)
	inputs, err := s.Repo.UnknownTaggedInputs(ctx, tx, thread)
	if err != nil {
		return n, err
	}
	for _, in := range inputs {
		tag := strings.TrimPrefix(strings.TrimSpace(in.SenderTag), "@")
		code, err := s.Repo.TitleByTag(ctx, tx, tag)
		if err != nil {
			return n, err
		}
		if code == "" {
			if c, ok := DictionaryCountry(tag); ok {
				code = c
			}
		}
		// A conflicting author (the real assignment names another country
		// than the tag) is never assigned by guesswork.
		if code == "" || (in.Assigned != "" && in.Assigned != code) {
			continue
		}
		side := ""
		switch code {
		case b.PartyA:
			side = "A"
		case b.PartyB:
			side = "B"
		}
		if side == "" {
			continue
		}
		if err := s.Repo.SetInputSide(ctx, tx, in.Thread, in.Round, in.Msg, in.Rev, in.Part, side); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// freezeRound snapshots exact revisions and opens one calculation attempt.
func (s *Service) Freeze(ctx context.Context, tx pgx.Tx, thread int64, initiator int64) (*pb.Job, error) {
	return s.freezeMode(ctx, tx, thread, false, initiator)
}

// RerunWith starts a new calculation for already computed inputs on behalf of
// one initiator. It refuses when a calculation is already in flight.
func (s *Service) RerunWith(ctx context.Context, tx pgx.Tx, thread, initiator int64) (*pb.Job, error) {
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if b.Status != "open" {
		return nil, errors.New("round_not_open")
	}
	running, err := s.Repo.RunningBattleJob(ctx, tx, thread, b.Round)
	if err != nil {
		return nil, err
	}
	if running {
		return nil, errors.New("already_running")
	}
	return s.freezeMode(ctx, tx, thread, true, initiator)
}

func (s *Service) freezeMode(ctx context.Context, tx pgx.Tx, thread int64, rerun bool, initiator int64) (*pb.Job, error) {
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if b.Status != "open" && b.Status != "frozen" {
		return nil, errors.New("round_not_open")
	}
	// A round without two decided sides is never frozen: the draft would
	// be a guess. The host picks the sides first (/bind_war wizard).
	if b.PartyA == "" || b.PartyB == "" {
		return nil, errors.New("no_parties")
	}
	// One calculation per round at a time: a job still pending, active or
	// sending refuses a duplicate enqueue.
	running, err := s.Repo.RunningBattleJob(ctx, tx, thread, b.Round)
	if err != nil {
		return nil, err
	}
	if running {
		return nil, errors.New("already_running")
	}
	// The snapshot carries the full round and the initiator, pinned at
	// click time: the real revs, every part of the latest revision of each
	// message and the real event day of each dated message. Parties and
	// sides never follow a later re-side or head change. The composition
	// is exactly WarEvents — the same rows the wars screen shows: every
	// active event of the conflict, legacy rows without a publication
	// included, deleted (voided) excluded, undated ones without a day.
	day, err := s.Repo.Day(ctx, tx)
	if err != nil {
		return nil, err
	}
	events, err := s.Repo.WarEvents(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, errors.New("no_inputs")
	}
	round := &domain.Round{PartyA: b.PartyA, PartyB: b.PartyB, A: []domain.Source{}, B: []domain.Source{}, Unknown: []domain.Source{}}
	pools := map[string]*domain.Pool{}
	for _, p := range events {
		src := domain.Source{ID: fmt.Sprintf("E%d.%d", p.Msg, p.Rev), Text: p.Body, Date: p.Day}
		switch p.Side {
		case "A":
			round.A = append(round.A, src)
		case "B":
			round.B = append(round.B, src)
		case "admin":
			round.Overrides = append(round.Overrides, src)
		default:
			round.Unknown = append(round.Unknown, src)
		}
		for _, pool := range s.ParsePools(p.Side, p.Body) {
			if old := pools[pool.ID]; old != nil {
				if pool.Max != nil && (old.Max == nil || *pool.Max > *old.Max) {
					old.Max = pool.Max
				}
				continue
			}
			pools[pool.ID] = &pool
		}
	}
	if notes, err := s.Repo.ArbiterNotes(ctx, tx, day, []string{b.PartyA, b.PartyB}); err == nil {
		for i, body := range notes {
			round.Overrides = append(round.Overrides, domain.Source{ID: fmt.Sprintf("N%d", i+1), Text: body, Date: day})
		}
	}
	for _, p := range pools {
		round.Pools = append(round.Pools, *p)
	}
	sort.Slice(round.Pools, func(i, j int) bool { return round.Pools[i].ID < round.Pools[j].ID })
	data, err := json.Marshal(struct {
		Round     *domain.Round `json:"round"`
		Initiator int64         `json:"initiator"`
	}{Round: round, Initiator: initiator})
	if err != nil {
		return nil, err
	}
	frozenID := uuid.NewString()
	if err := s.Repo.InsertFrozen(ctx, tx, frozenID, thread, b.Round, data, day); err != nil {
		return nil, err
	}
	// The round stays open: the calculation reads the immutable snapshot
	// above, message intake continues and a failed attempt never closes
	// the conflict.
	if err := s.Repo.SetBattleInitiator(ctx, tx, thread, b.Round, initiator); err != nil {
		return nil, err
	}
	metrics.BattleRounds.WithLabelValues("calculated").Inc()
	audit.Battle(b.No, b.Round, thread, "calculated", "open", b.PartyA, b.PartyB, len(events))
	// The world context is pinned to the newest materialized snapshot, not
	// to the head: the head is still being projected and has no snapshot
	// row yet. A calculation refuses to start without any world snapshot.
	ready, err := s.Repo.Ready(ctx, tx)
	if err != nil {
		return nil, err
	}
	world, exists, err := s.Repo.PinnedWorld(ctx, tx, ready)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errors.New("no_snapshot")
	}
	_, access, config, err := s.Repo.Revisions(ctx, tx)
	if err != nil {
		return nil, err
	}
	return s.Jobs.EnqueueWithInput(ctx, tx, bus.Battle, frozenID, frozenID, 1, &pb.Versions{Snapshot: uint64(world), AccessRevision: uint64(access), InputRevision: uint64(b.Version + 1), ConfigRevision: uint64(config)},
		jobs.Meta{Thread: thread, Round: b.Round, Position: b.Version + 1, Battle: b.No, Day: day}, time.Now().Add(6*time.Hour))
}

func (s *Service) Input(ctx context.Context, tx pgx.Tx, r *jobs.Run) (*domain.Round, error) {
	day, raw, err := s.Repo.FrozenInput(ctx, tx, r.Job.InputId)
	if err != nil {
		return nil, err
	}
	// The new snapshot object carries the full round and the initiator,
	// pinned at click time: the parties never follow a later re-side and
	// the sources never follow a later edit.
	var snap struct {
		Round     *domain.Round `json:"round"`
		Initiator int64         `json:"initiator"`
	}
	if json.Unmarshal(raw, &snap) == nil && snap.Round != nil {
		return snap.Round, nil
	}
	// Legacy array snapshots: exact revisions of one first part each, the
	// sides and the day read from the live rows.
	var revs []struct {
		Msg, Rev int64
		Side     string
	}
	if err := json.Unmarshal(raw, &revs); err != nil {
		return nil, err
	}
	b, err := s.Battle(ctx, tx, r.Meta.Thread)
	if err != nil {
		return nil, err
	}
	out := &domain.Round{PartyA: b.PartyA, PartyB: b.PartyB, A: []domain.Source{}, B: []domain.Source{}, Unknown: []domain.Source{}}
	pools := map[string]*domain.Pool{}
	for _, v := range revs {
		part, err := s.Repo.BattleInputFirstPart(ctx, tx, r.Meta.Thread, r.Meta.Round, v.Msg, v.Rev)
		if err != nil {
			continue
		}
		body, side, msgId, revNo := part.Body, part.Side, part.Msg, part.Rev
		src := domain.Source{ID: fmt.Sprintf("E%d.%d", msgId, revNo), Text: body, Date: day}
		switch side {
		case "A":
			out.A = append(out.A, src)
		case "B":
			out.B = append(out.B, src)
		case "admin":
			out.Overrides = append(out.Overrides, src)
		default:
			out.Unknown = append(out.Unknown, src)
		}
		for _, pool := range s.ParsePools(side, body) {
			if old := pools[pool.ID]; old != nil {
				if pool.Max != nil && (old.Max == nil || *pool.Max > *old.Max) {
					old.Max = pool.Max
				}
				continue
			}
			pools[pool.ID] = &pool
		}
	}
	if notes, err := s.Repo.ArbiterNotes(ctx, tx, day, []string{b.PartyA, b.PartyB}); err == nil {
		for i, body := range notes {
			out.Overrides = append(out.Overrides, domain.Source{ID: fmt.Sprintf("N%d", i+1), Text: body, Date: day})
		}
	}
	for _, p := range pools {
		out.Pools = append(out.Pools, *p)
	}
	sort.Slice(out.Pools, func(i, j int) bool { return out.Pools[i].ID < out.Pools[j].ID })
	return out, nil
}

var numberRE = regexp.MustCompile(`(\d{1,7})\s*(человек|людей|бойц|солдат|машин|самолёт|самолет|танк)`)
var unitRE = regexp.MustCompile(`(?i)\b(unit\d+|airgroup\d+|[A-Z]\d+)\b`)
var groupRE = regexp.MustCompile(`(?i)(?:групп[аы]?|отряд|сторон[аы]?)\s+([A-Z]\d+)\b`)

// parsePools extracts a stable pool per side, unit token and unit kind.
// Place IDs such as R7 or G are never mistaken for unit names.
func (s *Service) ParsePools(side, text string) []domain.Pool {
	if side != "A" && side != "B" {
		return nil
	}
	places := map[string]bool{}
	for _, p := range s.Scenario.Places {
		places[strings.ToLower(p.ID)] = true
	}
	unit := ""
	if m := groupRE.FindStringSubmatch(text); len(m) == 2 {
		unit = m[1]
	}
	if unit == "" {
		for _, candidate := range unitRE.FindAllString(text, -1) {
			if !places[strings.ToLower(candidate)] {
				unit = candidate
				break
			}
		}
	}
	if unit == "" {
		unit = strings.ToUpper(side) + "-force"
	}
	unit = strings.ToUpper(unit)
	var pools []domain.Pool
	for _, m := range numberRE.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[1])
		unitName := "people"
		switch m[2] {
		case "машин", "самолёт", "самолет", "танк":
			unitName = "vehicles"
		}
		id := strings.ToUpper(side) + "-" + unit + "-" + unitName
		max := n
		pools = append(pools, domain.Pool{ID: id, Side: side, Unit: unitName, Max: &max})
	}
	return pools
}

func (s *Service) Close(ctx context.Context, thread int64) error {
	return s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		rows, err := s.Repo.CloseBattle(ctx, tx, thread)
		if err == nil && rows > 0 {
			metrics.BattleRounds.WithLabelValues("closed").Inc()
			audit.Battle(0, 0, thread, "closed", "closed", "", "", 0)
		}
		return err
	})
}

// NextRound opens the next round of the battle. The caller already owns
// the transaction (Handle wraps every route): opening one here would take
// the game row lock a second time and deadlock against the outer one.
func (s *Service) NextRound(ctx context.Context, tx pgx.Tx, thread int64) (*Row, error) {
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if err := s.Repo.InsertBattle(ctx, tx, thread, b.Round+1, b.No, b.PartyA, b.PartyB, "open"); err != nil {
		return nil, err
	}
	out, err := s.Battle(ctx, tx, thread)
	if err == nil && out != nil {
		metrics.BattleRounds.WithLabelValues("opened").Inc()
		audit.Battle(out.No, out.Round, thread, "opened", "open", out.PartyA, out.PartyB, 0)
	}
	return out, err
}
