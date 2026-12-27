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
	NPCCountries []string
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
			return nil
		}
		scenarioJSON, err := json.Marshal(sc)
		if err != nil {
			return err
		}
		if err := s.Repo.InsertScenario(ctx, tx, sc.Version, scenarioJSON); err != nil {
			return err
		}
		npcList, err := s.npcCountryList()
		if err != nil {
			return err
		}
		orderMap := map[string]int{}
		for i, code := range npcList {
			orderMap[code] = i + 1
		}
		for _, c := range sc.Countries {
			var order *int
			on := false
			if c.Player == 0 {
				if n, ok := orderMap[c.Code]; ok {
					v := n
					order = &v
					on = true
				}
			}
			if err := s.Repo.InsertCountrySeed(ctx, tx, postgres.CountrySeed{
				Code: c.Code, Title: c.Title, Player: c.Player, NPCOrder: order,
				NPCEnabled: on, Profile: c.Profile,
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

func (s *Service) npcCountryList() ([]string, error) {
	byCode := map[string]domain.Country{}
	var all []string
	for _, c := range s.Scenario.Countries {
		byCode[c.Code] = c
		if c.Player == 0 {
			all = append(all, c.Code)
		}
	}
	if s.NPCCountries == nil {
		return all, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(s.NPCCountries))
	for _, code := range s.NPCCountries {
		c, ok := byCode[code]
		if !ok {
			return nil, errors.New("unknown_npc_country:" + code)
		}
		if c.Player != 0 {
			return nil, errors.New("npc_country_is_player:" + code)
		}
		if seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return out, nil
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
	last, err := s.Repo.LastRevisionState(ctx, tx, p.ID)
	if err == nil {
		rev, old, p.Sent, edited, p.Day, lastUpdate, void = last.Rev, last.Body, last.Sent, last.Edited, last.Day, last.UpdateID, last.Voided
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if rev > 0 && !p.Void && (void || p.Origin == "import" || old == p.Body || p.Edited.IsZero() || edited != nil && (p.Edited.Before(*edited) || p.Edited.Equal(*edited) && p.Update <= lastUpdate)) {
		return nil
	}
	if p.Void && (rev == 0 || void) {
		return nil
	}
	if p.Void {
		p.Body = old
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
	if err := s.Repo.InsertRevisionTagged(ctx, tx, p.ID, rev+1, head, p.Sent, edit, p.Day, p.User, p.Origin, p.Body, p.Void, p.Country, p.Update, p.SenderTag); err != nil {
		return err
	}
	event := "new"
	if rev > 0 {
		event = "edit"
	}
	if p.Void {
		event = "void"
	}
	metrics.Messages.WithLabelValues(p.Origin, event).Inc()
	audit.PublicPost(p.ID, rev+1, head, p.Origin, strconv.FormatInt(p.User, 10), p.Day, event, p.Body, p.Update)
	if outOfOrder || rev > 0 {
		return s.Rebuild(ctx, tx, head)
	}
	position, err := s.Repo.ActivePostCount(ctx, tx)
	if err != nil {
		return err
	}
	return s.scheduleExtract(ctx, tx, gen, jobs.Meta{Msg: p.ID, Rev: 1, Day: p.Day, Position: position, Target: head})
}
func (s *Service) scheduleExtract(ctx context.Context, tx pgx.Tx, gen int64, m jobs.Meta) error {
	_, err := s.Jobs.Enqueue(ctx, tx, bus.Extract, ref(m.Msg, m.Rev), gen, &pb.Versions{Snapshot: uint64(m.Position - 1), InputRevision: uint64(m.Rev)}, m, time.Now().Add(7*24*time.Hour))
	return err
}

func (s *Service) Rebuild(ctx context.Context, tx pgx.Tx, head int64) error {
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
	if err = state.World.Apply(src, x, s.Scenario.Entities); err != nil {
		return nil, ErrInvalid
	}
	state.Sources[src.ID] = r.Generation
	partial := len(x.Unresolved) > 0
	if partial {
		metrics.ExtractPartial.Inc()
	}
	summary := make([]string, 0, len(x.Effects))
	for _, e := range x.Effects {
		summary = append(summary, e.Subject+"."+e.Key+"="+e.Op+":"+e.Value)
	}
	audit.Extraction(m.Msg, m.Rev, r.Generation, len(x.Effects), len(x.Unresolved), strings.Join(summary, "; "))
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
	if m.Target > 0 {
		if err = s.publishSnapshot(ctx, tx, m.Target, state); err != nil {
			return nil, err
		}
	}
	return func() {
		if m.Target > 0 {
			s.Mark(m.Msg, partial)
		}
	}, nil
}
