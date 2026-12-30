package chronicle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/knowledge"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"time"
)

// Service owns public revisions, projections and the chronicle snapshot.
type Service struct {
	Repo         *postgres.Repo
	Jobs         *jobs.Service
	Knowledge    *knowledge.Service
	ScenarioPath string
	Admin        int64
	TZ           string
	Mark         func(int64, bool)
	Scenario     domain.Scenario
}

var (
	ErrInvalid = jobs.ErrInvalid
	ErrStale   = jobs.ErrStale
)

type Post struct {
	ID, User, Update           int64
	Body, Origin, Country, Day string
	Sent, Edited               time.Time
	Void                       bool
	SenderTag                  string
	// Dated marks a chronicle post whose ISO Day was recognised from the post
	// itself by the date component. Dated posts drive the game calendar and
	// replay the chronicle from cached extractions: the model is never asked
	// again for already accepted revisions.
	Dated bool
	// Silent marks a web-originated revision: the re-queued extract of the
	// revision must never arm a Telegram reaction, whatever the origin.
	Silent bool
}
type Projection struct {
	World   domain.World
	Sources map[string]int64
	Blocked bool
}

func (s *Service) Init(ctx context.Context) error {
	raw, err := s.Repo.LatestScenario(ctx)
	if err == nil {
		err = json.Unmarshal(raw, &s.Scenario)
	} else if errors.Is(err, pgx.ErrNoRows) {
		s.Scenario, err = domain.LoadScenario(s.ScenarioPath)
	}
	if err != nil {
		return err
	}
	sc := s.Scenario
	return s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		created, err := s.Repo.CreateInitialGame(ctx, tx, s.Admin, s.TZ, sc.Day, sc.Version)
		if err != nil {
			return err
		}
		if !created {
			match, err := s.Repo.InstallationMatches(ctx, tx, s.Admin, sc.Version)
			if err != nil {
				return err
			}
			if !match {
				return errors.New("installation_mismatch")
			}
			// Existing installations keep their countries; the title catalog
			// is filled so the web editor sees and renames them uniformly.
			return s.Repo.BackfillTitles(ctx, tx)
		}
		scenarioJSON, err := json.Marshal(sc)
		if err != nil {
			return err
		}
		if err := s.Repo.InsertScenario(ctx, tx, sc.Version, scenarioJSON); err != nil {
			return err
		}
		// A new game starts with an empty NPC list: every scenario country is
		// seeded without an NPC order and disabled, and the host enables NPCs
		// through the web panel or Telegram. npc.countries from the config is
		// ignored (legacy setting), and existing assignments are untouched.
		for _, c := range sc.Countries {
			if err := s.Repo.InsertCountrySeed(ctx, tx, postgres.CountrySeed{
				Code: c.Code, Title: c.Title, Player: c.Player, NPCOrder: nil,
				NPCEnabled: false, Profile: c.Profile,
			}); err != nil {
				return err
			}
		}
		for _, p := range sc.Places {
			data, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if err := s.Repo.InsertGeo(ctx, tx, sc.Version, postgres.PlaceSeed{
				ID: p.ID, Names: p.Names, From: p.From, Until: p.Until, Source: p.Source, Data: data,
			}); err != nil {
				return err
			}
		}
		// Fresh install: the catalog mirrors the seeded countries.
		if err := s.Repo.BackfillTitles(ctx, tx); err != nil {
			return err
		}
		state := Projection{World: sc.Initial(), Sources: map[string]int64{}}
		stateJSON, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := s.Repo.InsertInitialProjection(ctx, tx, stateJSON); err != nil {
			return err
		}
		return s.publishSnapshot(ctx, tx, 0, state)
	})
}

func (s *Service) publishSnapshot(ctx context.Context, tx pgx.Tx, head int64, state Projection) error {
	day, err := s.Repo.ReadyDay(ctx, tx, head, state.Blocked)
	if err != nil {
		return err
	}
	var plans []domain.Fact
	for _, f := range state.World.At(day) {
		switch f.Key {
		case "stage", "status", "promised_by", "parties":
			plans = append(plans, f)
		}
	}
	world, err := json.Marshal(state.World)
	if err != nil {
		return err
	}
	plansJSON, err := json.Marshal(plans)
	if err != nil {
		return err
	}
	sources, err := json.Marshal(state.Sources)
	if err != nil {
		return err
	}
	return s.Repo.InsertSnapshot(ctx, tx, head, world, plansJSON, sources)
}
func ref(id, rev int64) string { return fmt.Sprintf("E%d.%d", id, rev) }

// appendPost is called only with a group Message, an authenticated import or an explicit void.
func (s *Service) AppendPost(ctx context.Context, tx pgx.Tx, p Post) error {
	var rev, lastUpdate int64
	var old string
	var edited *time.Time
	var void bool
	inDay := p.Day
	last, err := s.Repo.LastRevisionState(ctx, tx, p.ID)
	if err == nil {
		rev, old, p.Sent, edited, p.Day, lastUpdate, void = last.Rev, last.Body, last.Sent, last.Edited, last.Day, last.UpdateID, last.Voided
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if rev > 0 && !p.Void {
		if p.Silent {
			// A silent web correction creates a revision on any real change
			// of the body or the day, whatever the edited timestamps say: a
			// date-only fix must not answer with a false success.
			if old == p.Body && (inDay == "" || inDay == p.Day) {
				return nil
			}
		} else if void || p.Origin == "import" || old == p.Body || p.Edited.IsZero() ||
			edited != nil && (p.Edited.Before(*edited) || p.Edited.Equal(*edited) && p.Update <= lastUpdate) {
			return nil
		}
	}
	if p.Void && (rev == 0 || void) {
		return nil
	}
	if p.Void {
		p.Body = old
		p.Dated = last.Dated
		p.Day = last.Day
	} else if rev > 0 {
		// An edit keeps the dated identity of the post: a date shift is
		// allowed whenever the component supplies a new ISO day.
		if !p.Dated {
			p.Dated = last.Dated
		}
		if p.Dated && inDay != "" {
			p.Day = inDay
		} else if p.Dated {
			p.Day = last.Day
		}
	}
	head, gen, today, err := s.Repo.AdvanceHeadDay(ctx, tx)
	if err != nil {
		return err
	}
	if p.Day == "" {
		p.Day = today
	}
	outOfOrder, err := s.Repo.HasLaterPost(ctx, tx, p.Day, p.Sent, p.ID)
	if err != nil {
		return err
	}
	var edit *time.Time
	if !p.Edited.IsZero() {
		edit = &p.Edited
	}
	if err := s.Repo.InsertRevisionTagged(ctx, tx, p.ID, rev+1, head, p.Sent, edit, p.Day, p.User, p.Origin, p.Body, p.Void, p.Country, p.Update, p.SenderTag, p.Dated); err != nil {
		return err
	}
	// Dated posts own the calendar: the game day is the maximum day of the
	// active dated revisions, so a post behind the head keeps its own day and
	// the first dated post replaces the manual date exactly once.
	if p.Dated {
		if _, err := s.Repo.RecomputeGameDay(ctx, tx); err != nil {
			return err
		}
	}
	event := "new"
	if rev > 0 {
		event = "edit"
	}
	if p.Void {
		event = "void"
	}
	metrics.Messages.WithLabelValues(p.Origin, event).Inc()
	audit.PublicPost(p.ID, rev+1, head, p.Origin, strconv.FormatInt(p.User, 10), p.Day, event, len(p.Body), p.Update)
	// A web event is synthetic: its id is negative and no reaction is
	// possible on a message that does not exist in the chat. A silent web
	// correction never arms a reaction either.
	notify := p.ID > 0 && p.Origin != "import" && !p.Void && !p.Silent
	if p.Dated || p.Silent {
		// Late insertion, edit or void of a dated post — and every silent
		// web correction, whatever the post is — never re-asks the model for
		// accepted revisions: cached extractions are replayed, only missing
		// parses are queued.
		if outOfOrder || rev > 0 || p.Void {
			return s.replayChronicle(ctx, tx, head, notifyID(p, notify))
		}
		// A plain dated append at the end of the chronicle follows the
		// ordinary single-queue path: no earlier revision is touched.
	} else if outOfOrder || rev > 0 {
		return s.rebuildFrom(ctx, tx, head, notifyID(p, notify))
	}
	position, err := s.Repo.ActivePostCount(ctx, tx)
	if err != nil {
		return err
	}
	return s.scheduleExtract(ctx, tx, gen, jobs.Meta{Msg: p.ID, Rev: 1, Day: p.Day, Position: position, Target: head, Notify: notify})
}

// notifyID maps the eligibility flag to the message id a rebuild must
// acknowledge: only the inbound event that triggered the rebuild, never the
// old messages the rebuild replays.
func notifyID(p Post, notify bool) int64 {
	if notify {
		return p.ID
	}
	return 0
}
func (s *Service) scheduleExtract(ctx context.Context, tx pgx.Tx, gen int64, m jobs.Meta) error {
	_, err := s.Jobs.Enqueue(ctx, tx, bus.Extract, ref(m.Msg, m.Rev), gen, &pb.Versions{Snapshot: uint64(m.Position - 1), InputRevision: uint64(m.Rev)}, m, time.Now().Add(7*24*time.Hour))
	return err
}

func (s *Service) Rebuild(ctx context.Context, tx pgx.Tx, head int64) error {
	return s.rebuildFrom(ctx, tx, head, 0)
}

// Replay is the exported wrapper over replayChronicle: the war settlement
// calls it once to fold the archived posts into a fresh projection.
func (s *Service) Replay(ctx context.Context, tx pgx.Tx, head int64) error {
	return s.replayChronicle(ctx, tx, head, 0)
}

// replayChronicle recomputes the chronicle after a dated late insertion, edit
// or void. Like a rebuild it bumps the generation, supersedes the old extract
// jobs and folds every active post into a fresh projection — but the model is
// never asked again for accepted revisions: every post with a stored
// extraction (LatestEffectSetAny, as in knowledge_reextract) is replayed
// synchronously through the ordinary Apply path, and only revisions whose
// parse is missing enter the extract queue. Each queued job carries the refs
// of the following contiguous cached tail in its Meta; its Apply replays that
// tail in the same transaction, without reactions, and only the last position
// of the whole batch publishes the snapshot. Concurrent pending positions are
// safe: the supersede above removes them and this fold rebuilds everything.
func (s *Service) replayChronicle(ctx context.Context, tx pgx.Tx, head, notify int64) error {
	return s.replay(ctx, tx, head, notify, nil)
}

// ReExtract re-runs, on an explicit host action only, the extraction of one
// active revision — accepted, empty or failed before. The stored parse of
// exactly this revision is ignored (the post goes back to the model), every
// other post of the chronicle replays from its cached extraction through the
// ordinary Apply path, and only the selected revision enters the extract
// queue in its chronological position, with Notify off: no reaction is ever
// sent. The previous published snapshot stays readable until the new one is
// published by the job (or its last cached ref); the game day of the post is
// kept, so a repeat never moves the calendar.
func (s *Service) ReExtract(ctx context.Context, tx pgx.Tx, head, msg, rev int64) error {
	return s.replay(ctx, tx, head, 0, &postgres.PostRef{Msg: msg, Rev: rev})
}

// replay is replayChronicle with an optional cache hole: the one revision
// whose stored parse must be ignored and re-asked from the model.
func (s *Service) replay(ctx context.Context, tx pgx.Tx, head, notify int64, hole *postgres.PostRef) error {
	gen, err := s.Repo.BumpGeneration(ctx, tx)
	if err != nil {
		return err
	}
	if err := s.Repo.SupersedeExtractJobs(ctx, tx); err != nil {
		return err
	}
	state := Projection{World: s.Scenario.Initial(), Sources: map[string]int64{}}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := s.Repo.InsertProjection(ctx, tx, gen, stateJSON); err != nil {
		return err
	}
	posts, err := s.Repo.ActivePostsInOrder(ctx, tx)
	if err != nil {
		return err
	}
	kind := "dated_event"
	if hole != nil {
		kind = "reprocess"
	}
	audit.Rebuild(gen, head, len(posts), kind)
	if len(posts) == 0 {
		// Empty end of history is safe: nothing to fold, calendar untouched.
		return s.publishSnapshot(ctx, tx, head, state)
	}
	// Cached parses are read before the generation moves; the hole revision
	// is deliberately left uncached: it is the one the model re-runs.
	cache := make([]*pb.Extraction, len(posts))
	cached := 0
	for i, p := range posts {
		if hole != nil && p.Msg == hole.Msg && p.Rev == hole.Rev {
			continue
		}
		x, err := s.cachedExtraction(ctx, tx, p.Msg, p.Rev)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		cache[i] = x
		cached++
	}
	if cached == len(posts) {
		// Defensive: everything already parsed — no queue round at all.
		if err := s.applyRange(ctx, tx, gen, posts, cache, 0, len(posts), 0); err != nil {
			return err
		}
		final, err := s.Repo.ProjectionState(ctx, tx, gen, int64(len(posts)))
		if err != nil {
			return err
		}
		var state Projection
		if err := json.Unmarshal(final, &state); err != nil {
			return err
		}
		return s.publishSnapshot(ctx, tx, head, state)
	}
	queued := false
	for i := 0; i < len(posts); {
		if cache[i] != nil {
			// Prefix of cached revisions: replayed synchronously.
			end := i
			for end < len(posts) && cache[end] != nil {
				end++
			}
			if err := s.applyRange(ctx, tx, gen, posts, cache, i, end, 0); err != nil {
				return err
			}
			i = end
			continue
		}
		m := jobs.Meta{Msg: posts[i].Msg, Rev: posts[i].Rev, Day: posts[i].Day, Position: int64(i + 1)}
		if notify != 0 && m.Msg == notify {
			m.Notify = true
		}
		j := i + 1
		for j < len(posts) && cache[j] != nil {
			j++
		}
		// Every queued job carries the refs of its following contiguous
		// cached tail; the tail that reaches the end of the chronicle ends
		// with the ref that publishes the snapshot.
		if j > i+1 {
			m.Refs = make([]jobs.Ref, 0, j-i-1)
			for k := i + 1; k < j; k++ {
				m.Refs = append(m.Refs, jobs.Ref{Msg: posts[k].Msg, Rev: posts[k].Rev, Day: posts[k].Day, Target: k == len(posts)-1})
			}
			if j == len(posts) {
				// The tail reaches the end: the last ref publishes, so the job
				// must know the head to pass it down.
				m.Target = head
			}
		} else if j == len(posts) {
			m.Target = head
		}
		if err := s.scheduleExtract(ctx, tx, gen, m); err != nil {
			return err
		}
		queued = true
		i = j
	}
	if !queued {
		final, err := s.Repo.ProjectionState(ctx, tx, gen, int64(len(posts)))
		if err != nil {
			return err
		}
		var state Projection
		if err := json.Unmarshal(final, &state); err != nil {
			return err
		}
		return s.publishSnapshot(ctx, tx, head, state)
	}
	return nil
}

// cachedExtraction loads the newest stored parse of one revision and converts
// it to the wire shape used by the replay: shared by the initial cache build
// and by the tail replay inside Apply. A missing parse reports ErrNoRows.
func (s *Service) cachedExtraction(ctx context.Context, tx pgx.Tx, msg, rev int64) (*pb.Extraction, error) {
	raw, unresolved, err := s.Repo.LatestEffectSetAny(ctx, tx, msg, rev)
	if err != nil {
		return nil, err
	}
	var effects []domain.Effect
	if err = json.Unmarshal(raw, &effects); err != nil {
		return nil, err
	}
	var unres []string
	if err = json.Unmarshal(unresolved, &unres); err != nil {
		return nil, err
	}
	if unres == nil {
		// A null unresolved column must marshal back as a real array, never
		// as null: the extract schema rejects null.
		unres = []string{}
	}
	x := pb.Extraction{Unresolved: unres}
	for _, e := range effects {
		x.Effects = append(x.Effects, &pb.Effect{Subject: e.Subject, Key: e.Key, Value: e.Value, Op: e.Op, At: e.At, Quote: e.Quote})
	}
	return &x, nil
}

// applyRange folds posts[from:to] through the ordinary Apply path from their
// cached extractions. No job, no reactions: the returned hook is dropped.
func (s *Service) applyRange(ctx context.Context, tx pgx.Tx, gen int64, posts []postgres.PostRef, cache []*pb.Extraction, from, to int, target int64) error {
	for i := from; i < to; i++ {
		m := jobs.Meta{Msg: posts[i].Msg, Rev: posts[i].Rev, Day: posts[i].Day, Position: int64(i + 1)}
		if target > 0 && i == to-1 {
			m.Target = target
		}
		if _, err := s.Apply(ctx, tx, &jobs.Run{Generation: gen, Meta: m},
			&pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: cache[i]}}); err != nil {
			return fmt.Errorf("replay E%d.%d: %w", posts[i].Msg, posts[i].Rev, err)
		}
	}
	return nil
}

// rebuildFrom replays every active post into a fresh generation. notify is
// the message id of the inbound event that triggered the rebuild, 0 when the
// rebuild has no Telegram origin (web edit, admin void): its extract is the
// only one of the batch marked for a reaction.
func (s *Service) rebuildFrom(ctx context.Context, tx pgx.Tx, head, notify int64) error {
	gen, err := s.Repo.BumpGeneration(ctx, tx)
	if err != nil {
		return err
	}
	if err := s.Repo.SupersedeExtractJobs(ctx, tx); err != nil {
		return err
	}
	state := Projection{World: s.Scenario.Initial(), Sources: map[string]int64{}}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := s.Repo.InsertProjection(ctx, tx, gen, stateJSON); err != nil {
		return err
	}
	posts, err := s.Repo.ActivePostsInOrder(ctx, tx)
	if err != nil {
		return err
	}
	metas := make([]jobs.Meta, 0, len(posts))
	for _, p := range posts {
		metas = append(metas, jobs.Meta{Msg: p.Msg, Rev: p.Rev, Day: p.Day})
	}
	audit.Rebuild(gen, head, len(metas), "edit_or_void")
	if len(metas) == 0 {
		return s.publishSnapshot(ctx, tx, head, state)
	}
	for i, m := range metas {
		m.Position = int64(i + 1)
		if i == len(metas)-1 {
			m.Target = head
		}
		if notify != 0 && m.Msg == notify {
			m.Notify = true
		}
		if err = s.scheduleExtract(ctx, tx, gen, m); err != nil {
			return err
		}
	}
	return nil
}
func (s *Service) Source(ctx context.Context, tx pgx.Tx, m jobs.Meta) (domain.Source, error) {
	src := domain.Source{ID: ref(m.Msg, m.Rev), Date: m.Day}
	body, country, author, tag, err := s.Repo.SourceText(ctx, tx, m.Msg, m.Rev)
	src.Text, src.Country, src.Author, src.AuthorTag = body, country, author, tag
	// No historical tag: attach the current getChatMember hint as a clearly
	// separate current value. The stored record stays empty and author_tag is
	// never overwritten by it.
	if tag == "" && author > 0 {
		if hint, herr := s.Repo.TagHint(ctx, tx, author); herr == nil && hint != "" {
			src.CurrentTagHint = hint
		}
	}
	return src, err
}
func (s *Service) preparePost(ctx context.Context, tx pgx.Tx, r *jobs.Run, p *pb.PublicPost) error {
	allowed, err := s.Knowledge.Allowed(ctx, tx, r)
	if err != nil {
		return err
	}
	if !allowed.Check(p.Refs) || len(p.Text) == 0 || len(p.Text) > 1200 || p.Thread == "" || p.Action == "" || p.Kind == "" {
		return ErrInvalid
	}
	rows, err := s.Repo.PrepareNPCDelivery(ctx, tx, r.Job.JobId, p.Text)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrStale
	}
	return nil
}

func extraction(v *pb.Extraction) domain.Extraction {
	x := domain.Extraction{Effects: []domain.Effect{}, Unresolved: append([]string{}, v.Unresolved...)}
	if x.Unresolved == nil {
		// A nil slice marshals as null, which the extract schema rejects.
		x.Unresolved = []string{}
	}
	for _, e := range v.Effects {
		x.Effects = append(x.Effects, domain.Effect{Subject: e.Subject, Key: e.Key, Value: e.Value, Op: e.Op, At: e.At, Quote: e.Quote})
	}
	return x
}
func (s *Service) Apply(ctx context.Context, tx pgx.Tx, r *jobs.Run, v *pb.PublicResult) (func(), error) {
	if v.GetNpc() != nil {
		return nil, s.preparePost(ctx, tx, r, v.GetNpc())
	}
	var state Projection
	m := r.Meta
	stateJSON, err := s.Repo.ProjectionState(ctx, tx, r.Generation, m.Position-1)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(stateJSON, &state); err != nil {
		return nil, err
	}
	src, err := s.Source(ctx, tx, m)
	if err != nil {
		return nil, err
	}
	x := extraction(v.GetExtraction())
	data, err := json.Marshal(x)
	if err != nil || domain.Validate("extract", data) != nil {
		return nil, ErrInvalid
	}
	var fix domain.Extraction
	raw, err := s.Repo.LastCorrection(ctx, tx, m.Msg, m.Rev)
	if err == nil {
		if err := json.Unmarshal(raw, &fix); err != nil {
			return nil, err
		}
		x = fix
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if strings.HasPrefix(src.Text, "[media]") {
		x = domain.Extraction{Unresolved: []string{src.Text}}
	}
	// Host-created countries resolve exactly like scenario seeds in the
	// extraction validation. The merge keeps the scenario aliases beside the
	// catalog ones, and the explicit catalog is the country_title codes.
	var entities map[string][]string
	var codes []string
	if s.Knowledge != nil && s.Knowledge.DynamicEntities != nil {
		if dyn, derr := s.Knowledge.DynamicEntities(ctx, tx); derr == nil {
			entities, codes = domain.MergeEntities(s.Scenario.Entities, dyn)
		}
	}
	if entities == nil {
		entities = s.Scenario.Entities
	}
	if err = state.World.Apply(src, x, entities, domain.CountrySet(codes)); err != nil {
		return nil, ErrInvalid
	}
	state.Sources[src.ID] = r.Generation
	// Affected countries: the author's binding, plus every country named by
	// an effect (control/prime_minister values and country-scoped subjects).
	// One event may touch several countries; each gets its own row.
	affected := map[string]string{}
	if src.Country != "" {
		for _, c := range strings.Split(src.Country, ",") {
			if c = strings.TrimSpace(c); c != "" {
				affected[c] = "author"
			}
		}
	}
	for _, e := range x.Effects {
		for _, c := range affectedOf(entities, e) {
			affected[c] = "effect"
		}
	}
	// The binding is recomputed on every application: with an empty parse
	// the stale effect and author rows are cleared, while the manual host
	// rows survive (SetPostCountries keeps source='host').
	if err := s.Repo.SetPostCountries(ctx, tx, m.Msg, m.Rev, affected); err != nil {
		return nil, err
	}
	partial := len(x.Unresolved) > 0
	if partial {
		metrics.ExtractPartial.Inc()
	}
	audit.Extraction(m.Msg, m.Rev, r.Generation, len(x.Effects), len(x.Unresolved))
	state.Blocked = state.Blocked || partial
	effects, err := json.Marshal(append([]domain.Effect{}, x.Effects...))
	if err != nil {
		return nil, err
	}
	unresolved, err := json.Marshal(append([]string{}, x.Unresolved...))
	if err != nil {
		return nil, err
	}
	if err := s.Repo.InsertEffectSet(ctx, tx, m.Msg, m.Rev, r.Generation, postgres.EffectSet{
		InputHash: fmt.Sprintf("%x", sha256.Sum256([]byte(src.Text))), Bundle: bus.Bundle,
		Effects: effects, Unresolved: unresolved,
	}); err != nil {
		return nil, err
	}
	stateOut, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if err := s.Repo.SaveProjection(ctx, tx, stateOut, m.Position, r.Generation); err != nil {
		return nil, err
	}
	if m.Target > 0 && len(m.Refs) == 0 {
		if err = s.publishSnapshot(ctx, tx, m.Target, state); err != nil {
			return nil, err
		}
	}
	// The cached tail attached to this job is replayed in the same
	// transaction through the ordinary Apply path: no model call, no
	// reactions, and only the last ref of the batch carries Target and
	// publishes the snapshot.
	for i, rf := range m.Refs {
		x, err := s.cachedExtraction(ctx, tx, rf.Msg, rf.Rev)
		if err != nil {
			return nil, fmt.Errorf("load ref E%d.%d: %w", rf.Msg, rf.Rev, err)
		}
		rm := jobs.Meta{Msg: rf.Msg, Rev: rf.Rev, Day: rf.Day, Position: m.Position + int64(i) + 1}
		if rf.Target && m.Target > 0 {
			rm.Target = m.Target
		}
		if _, err := s.Apply(ctx, tx, &jobs.Run{Generation: r.Generation, Meta: rm},
			&pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: x}}); err != nil {
			return nil, fmt.Errorf("replay ref E%d.%d: %w", rf.Msg, rf.Rev, err)
		}
	}
	return func() {
		// The reaction fires only after the transaction committed: a Telegram
		// outage must never roll back the applied event.
		if m.Notify {
			s.Mark(m.Msg, partial)
		}
	}, nil
}

// affectedOf lists the countries an effect touches: a control or
// prime_minister value (a country code), or a subject scoped to one
// (ES.ports). Unknown shapes contribute nothing.
func affectedOf(entities map[string][]string, e domain.Effect) []string {
	var out []string
	switch e.Key {
	case "control", "prime_minister":
		v := strings.ToUpper(strings.TrimSpace(e.Value))
		if _, ok := entities[v]; ok || isKnownCountryCode(v) {
			out = append(out, v)
		}
	}
	subject := strings.ToUpper(strings.SplitN(e.Subject, ".", 2)[0])
	if subject != "" && subject != e.Value && (entities[subject] != nil || isKnownCountryCode(subject)) {
		out = append(out, subject)
	}
	return out
}

// isKnownCountryCode mirrors the historical code list used by world checks;
// dynamic codes resolve through the entities map instead.
func isKnownCountryCode(v string) bool {
	switch v {
	case "ES", "PT", "PL", "CN", "AU", "CA", "BR", "AR", "NL", "BE", "TR", "IR", "MX",
		"GB", "DE", "JP", "US", "FR", "IT", "SU", "RU", "LV", "LT", "EE", "CZ", "HU",
		"RO", "BG", "YU", "GR", "SE", "NO", "DK", "FI", "CH", "AT", "EG", "AL", "MN":
		return true
	}
	return false
}
