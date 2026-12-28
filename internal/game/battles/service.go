package battles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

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

// AutoParties decides the two sides of a battle topic from the full
// history of real authors of the round plus the topic title. One author
// whose own tag contradicts their real assignment contributes nothing: a
// single person is never two participants. Two distinct trusted countries
// bind; anything else — one country, three, a conflict — refuses to
// guess. The order is stable: sorted codes.
func (s *Service) AutoParties(ctx context.Context, tx pgx.Tx, thread int64, title string) (a, b string, ok bool, err error) {
	// The topic title is the strongest trusted evidence: an unambiguous
	// title («Японо-китайский конфликт») decides, foreign observers among
	// the authors never invalidate it.
	titleCodes := titleCountries(title)
	if len(titleCodes) == 2 {
		return titleCodes[0], titleCodes[1], true, nil
	}
	codes := append([]string{}, titleCodes...)
	authors, err := s.Repo.RoundAuthors(ctx, tx, thread)
	if err != nil {
		return "", "", false, err
	}
	for _, author := range authors {
		set := map[string]bool{}
		code, err := s.Repo.PlayerCountryCode(ctx, tx, author)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", "", false, err
		}
		if code != "" {
			set[code] = true
		}
		tags, err := s.Repo.AuthorHistoricalTags(ctx, tx, thread, author)
		if err != nil {
			return "", "", false, err
		}
		for _, tag := range tags {
			code, err := s.Repo.TitleByTag(ctx, tx, strings.TrimPrefix(strings.TrimSpace(tag), "@"))
			if err != nil {
				return "", "", false, err
			}
			if code != "" {
				set[code] = true
			}
		}
		// A contradictory author (tag names one country, the real
		// assignment another) stays out: no guess, no double vote.
		if len(set) == 1 {
			for code := range set {
				codes = append(codes, code)
			}
		}
	}
	sort.Strings(codes)
	codes = slices.Compact(codes)
	if len(codes) != 2 {
		return "", "", false, nil
	}
	return codes[0], codes[1], true, nil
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
		if country, err := s.Repo.PlayerCountryCode(ctx, tx, user); err == nil {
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
	if side != "" && !trusted {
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
	rev, err := s.Repo.NextBattleInputRev(ctx, tx, thread, b.Round, msg)
	if err != nil {
		return err
	}
	st, err := s.Repo.State(ctx, tx)
	if err != nil {
		return err
	}
	err = s.Repo.InsertBattlePartFull(ctx, tx, thread, b.Round, msg, rev, st.Chat, 0, side, body, sent, edited, update, user, historicalTag)
	if err == nil {
		audit.BattleInput(thread, int64(b.Round), msg, rev, user, side, edited != nil)
	}
	return err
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

// RerunWith starts a new calculation for already frozen inputs on behalf of
// one initiator.
func (s *Service) RerunWith(ctx context.Context, tx pgx.Tx, thread, initiator int64) (*pb.Job, error) {
	// rerunRound starts a new calculation for already frozen inputs (for example
	// after an unknown or failed private delivery). It refuses when a calculation
	// is already in flight.
	b, err := s.Battle(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if b.Status != "frozen" {
		return nil, errors.New("round_not_frozen")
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
	if b.Status != "open" && (!rerun || b.Status != "frozen") {
		return nil, errors.New("round_not_open")
	}
	// A round without two decided sides is never frozen: the draft would
	// be a guess. The host picks the sides first (/bind_war wizard).
	if b.PartyA == "" || b.PartyB == "" {
		return nil, errors.New("no_parties")
	}
	count, err := s.Repo.BattleInputCount(ctx, tx, thread, b.Round)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, errors.New("no_inputs")
	}
	revs, err := s.Repo.BattleInputRefs(ctx, tx, thread, b.Round)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(revs)
	if err != nil {
		return nil, err
	}
	frozenID := uuid.NewString()
	day, err := s.Repo.Day(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := s.Repo.InsertFrozen(ctx, tx, frozenID, thread, b.Round, data, day); err != nil {
		return nil, err
	}
	if err := s.Repo.FreezeBattle(ctx, tx, thread, b.Round); err != nil {
		return nil, err
	}
	// The draft is confidential to the initiating host.
	if err := s.Repo.SetBattleInitiator(ctx, tx, thread, b.Round, initiator); err != nil {
		return nil, err
	}
	metrics.BattleRounds.WithLabelValues("frozen").Inc()
	audit.Battle(b.No, b.Round, thread, "frozen", "frozen", b.PartyA, b.PartyB, count)
	head, access, config, err := s.Repo.Revisions(ctx, tx)
	if err != nil {
		return nil, err
	}
	return s.Jobs.EnqueueWithInput(ctx, tx, bus.Battle, frozenID, frozenID, 1, &pb.Versions{Snapshot: uint64(head), AccessRevision: uint64(access), InputRevision: uint64(b.Version + 1), ConfigRevision: uint64(config)},
		jobs.Meta{Thread: thread, Round: b.Round, Position: b.Version + 1, Battle: b.No, Day: day}, time.Now().Add(6*time.Hour))
}

func (s *Service) Input(ctx context.Context, tx pgx.Tx, r *jobs.Run) (*domain.Round, error) {
	day, raw, err := s.Repo.FrozenInput(ctx, tx, r.Job.InputId)
	if err != nil {
		return nil, err
	}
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

func (s *Service) NextRound(ctx context.Context, thread int64) (*Row, error) {
	var out *Row
	err := s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		b, err := s.Battle(ctx, tx, thread)
		if err != nil {
			return err
		}
		if err := s.Repo.InsertBattle(ctx, tx, thread, b.Round+1, b.No, b.PartyA, b.PartyB, "open"); err != nil {
			return err
		}
		out, err = s.Battle(ctx, tx, thread)
		if err == nil && out != nil {
			metrics.BattleRounds.WithLabelValues("opened").Inc()
			audit.Battle(out.No, out.Round, thread, "opened", "open", out.PartyA, out.PartyB, 0)
		}
		return err
	})
	return out, err
}
