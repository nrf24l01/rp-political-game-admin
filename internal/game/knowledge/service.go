package knowledge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Service owns allowed knowledge sources and the read tools.
type Service struct {
	Repo     *postgres.Repo
	Scenario domain.Scenario
	Key      [32]byte
	Battles  *battles.Service
	// DynamicEntities supplies the host-created countries (code → names) so
	// they resolve in the context and the extraction validation exactly like
	// scenario seeds.
	DynamicEntities func(ctx context.Context, tx pgx.Tx) (map[string][]string, error)
}

var (
	ErrStale   = jobs.ErrStale
	ErrInvalid = jobs.ErrInvalid
)

func (s *Service) grant(r *jobs.Run) []byte {
	mac := hmac.New(sha256.New, s.Key[:])
	_, _ = fmt.Fprint(mac, r.Job.JobId, r.Attempt)
	return mac.Sum(nil)
}

func rowsToSources(rows []postgres.SourceRow) []domain.Source {
	out := make([]domain.Source, 0, len(rows))
	for _, r := range rows {
		// Author is intentionally omitted here: the answer and NPC contexts
		// must not carry raw Telegram ids (an author may be the admin).
		// The extract stage receives the author through chronicle.Source.
		out = append(out, domain.Source{
			ID: r.ID, Text: r.Body, Date: r.Day, Country: r.Country,
			AuthorTag: r.SenderTag,
		})
	}
	return out
}

// attachTagHints fills the current tag hint (getChatMember) for authors whose
// historical sender_tag was never recorded. The hint is a current value and
// travels in CurrentTagHint only: it never replaces AuthorTag, which stays
// the historical sender_tag (or empty when Telegram did not send one).
func (s *Service) attachTagHints(ctx context.Context, tx pgx.Tx, rows []postgres.SourceRow) []domain.Source {
	srcs := rowsToSources(rows)
	missing := map[int64]bool{}
	for _, r := range rows {
		if r.Author.Valid && r.SenderTag == "" {
			missing[r.Author.Int64] = true
		}
	}
	if len(missing) == 0 {
		return srcs
	}
	// Match rows back to sources by id: one hint covers all revisions of the
	// same author.
	for author := range missing {
		hint, err := s.Repo.TagHint(ctx, tx, author)
		if err == nil && hint != "" {
			for i, r := range rows {
				if r.Author.Int64 == author {
					srcs[i].CurrentTagHint = hint
				}
			}
		}
	}
	return srcs
}

// snapshotWorldAt loads the whole snapshot facts of one pinned snapshot and
// drops backdated effects whose disclosing post was not visible that day.
func (s *Service) snapshotWorldAt(ctx context.Context, tx pgx.Tx, snapshot int64, day string) (domain.World, error) {
	var w domain.World
	raw, err := s.Repo.SnapshotFacts(ctx, tx, snapshot)
	if err != nil {
		return w, err
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return w, err
	}
	// A backdated effect can predate the post that disclosed it. Do not expose
	// that post through a fact's quote or grant its ID to a historical question.
	var refs []string
	for _, f := range w.Facts {
		if strings.HasPrefix(f.Ref, "E") && f.Since <= day {
			refs = append(refs, f.Ref)
		}
	}
	if len(refs) == 0 {
		return w, nil
	}
	ids, err := s.Repo.VisibleRefs(ctx, tx, snapshot, day, refs)
	if err != nil {
		return w, err
	}
	visible := domain.Allowed{}
	for _, id := range ids {
		visible[id] = true
	}
	w.Facts = slices.DeleteFunc(w.Facts, func(f domain.Fact) bool {
		return strings.HasPrefix(f.Ref, "E") && !visible[f.Ref]
	})
	return w, nil
}

func (s *Service) snapshotWorld(ctx context.Context, tx pgx.Tx, r *jobs.Run) (domain.World, error) {
	w, err := s.snapshotWorldAt(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day)
	if err != nil {
		return w, err
	}
	// A backdated effect can predate the post that disclosed it. Do not expose
	// that post through a fact's quote or grant its ID to a historical question.
	var refs []string
	for _, f := range w.Facts {
		if strings.HasPrefix(f.Ref, "E") && f.Since <= r.Meta.Day {
			refs = append(refs, f.Ref)
		}
	}
	if len(refs) == 0 {
		return w, nil
	}
	ids, err := s.Repo.VisibleRefs(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day, refs)
	if err != nil {
		return w, err
	}
	visible := domain.Allowed{}
	for _, id := range ids {
		visible[id] = true
	}
	w.Facts = slices.DeleteFunc(w.Facts, func(f domain.Fact) bool {
		return strings.HasPrefix(f.Ref, "E") && !visible[f.Ref]
	})
	return w, nil
}

// Keep aliases and geography on the same historical date. Never copy country
// records (which also contain player addresses) into the public catalog.
func (s *Service) catalog(ctx context.Context, tx pgx.Tx, day string) (domain.Scenario, []string) {
	cat := domain.Scenario{Entities: make(map[string][]string)}
	maps.Copy(cat.Entities, s.Scenario.Entities)
	var codes []string
	if s.DynamicEntities != nil {
		if dyn, err := s.DynamicEntities(ctx, tx); err == nil {
			// Merge, never overwrite: the catalog title rides behind the
			// scenario aliases, so scenario spellings keep resolving.
			cat.Entities, codes = domain.MergeEntities(s.Scenario.Entities, dyn)
		}
	}
	add := func(id string, names ...string) {
		for _, name := range names {
			if name != "" && !slices.Contains(cat.Entities[id], name) {
				cat.Entities[id] = append(slices.Clone(cat.Entities[id]), name)
			}
		}
	}
	for _, c := range s.Scenario.Countries {
		add(c.Code, c.Title)
	}
	for _, p := range s.Scenario.Places {
		if p.From == "" || day < p.From || day > p.Until || p.Source == "" {
			delete(cat.Entities, p.ID)
			continue
		}
		cat.Places = append(cat.Places, p)
		add(p.ID, p.Names...)
	}
	return cat, codes
}

func canonical(s domain.Scenario, name string) string {
	if id, ok := s.Resolve(name); ok {
		return id
	}
	return strings.TrimSpace(name)
}

// Each SQL pattern represents one entity with literal alternatives. Word
// boundaries prevent short IDs such as G and ES from matching GB and ESX.
func namePatterns(s domain.Scenario, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		id := canonical(s, name)
		alts := []string{regexp.QuoteMeta(id)}
		for _, alias := range s.Entities[id] {
			if alias != "" && alias != id {
				alts = append(alts, regexp.QuoteMeta(alias))
			}
		}
		out = append(out, `\m(`+strings.Join(alts, "|")+`)\M`)
	}
	return out
}

func mentions(s domain.Scenario, text string) map[string]bool {
	words := func(str string) string {
		fields := strings.FieldsFunc(strings.ToLower(str), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		return " " + strings.Join(fields, " ") + " "
	}
	text = words(text)
	ids := map[string]bool{}
	for id, aliases := range s.Entities {
		for _, name := range append([]string{id}, aliases...) {
			if name != "" && strings.Contains(text, words(name)) {
				ids[id] = true
				break
			}
		}
	}
	return ids
}

func PublicRun(r *jobs.Run) bool {
	return r != nil && r.Job != nil && r.Job.GameId == "1" && r.Job.Expected != nil &&
		r.Job.JobId != "" && r.Attempt != "" && r.Meta.Day != "" &&
		(r.Job.Kind == bus.Answer || r.Job.Kind == bus.Battle || r.Job.Kind == bus.NPC)
}

// KnowledgePage is the web read model of one snapshot view: the world facts
// as stored at that day and the public sources behind them.
type KnowledgePage struct {
	Day      string          `json:"day"`
	Snapshot int64           `json:"snapshot"`
	Facts    []FactView      `json:"facts"`
	Sources  []domain.Source `json:"sources"`
}

// FactView is one fact with the source that disclosed it.
type FactView struct {
	Subject string `json:"subject"`
	Key     string `json:"key"`
	Value   string `json:"value"`
	Ref     string `json:"ref"`
	Since   string `json:"since"`
	Until   string `json:"until"`
	Status  string `json:"status"`
}

// Preview mirrors the exact visibility pipeline of Public for one NPC country
// view: snapshot facts for the day, VisibleRefs filtering for backdated
// effects, the same evidence selection. It registers nothing and calls no
// model: a pure read of what the engine is allowed to know for that country.
// country=="" means the full host view (all stored facts and sources).
func (s *Service) Preview(ctx context.Context, tx pgx.Tx, day, country, query string) (*KnowledgePage, error) {
	head, err := s.Repo.CurrentHead(ctx, tx)
	if err != nil {
		return nil, err
	}
	w, err := s.snapshotWorldAt(ctx, tx, head, day)
	if err != nil {
		return nil, err
	}
	cat, _ := s.catalog(ctx, tx, day)
	ids := mentions(cat, query)
	if country != "" {
		ids[country] = true
	}
	var required, related []string
	for _, f := range w.Facts {
		if f.Ref != "" {
			required = append(required, f.Ref)
		}
	}
	for _, f := range w.Reports {
		if f.Since <= day && (ids[f.Subject] || country != "") {
			related = append(related, f.Ref)
		}
	}
	rows, err := s.Repo.ContextSources(ctx, tx, head, day, strings.TrimSpace(query),
		required, related, namePatterns(cat, slices.Collect(maps.Keys(ids))), country)
	if err != nil {
		return nil, err
	}
	sources := s.attachTagHints(ctx, tx, rows)
	if sources == nil {
		sources = []domain.Source{}
	}
	page := &KnowledgePage{Day: day, Snapshot: head, Sources: sources}
	// Country view: the same subject ownership rule the NPC context uses —
	// a fact is shown to country X only when the subject belongs to X or the
	// fact was disclosed by a source of X. The host view sees everything.
	facts := w.At(day)
	for _, f := range facts {
		if country != "" && !factVisibleTo(f, country, page.Sources) {
			continue
		}
		page.Facts = append(page.Facts, FactView{
			Subject: f.Subject, Key: f.Key, Value: f.Value, Ref: f.Ref,
			Since: f.Since, Until: f.Until, Status: f.Status,
		})
	}
	if page.Facts == nil {
		page.Facts = []FactView{}
	}
	return page, nil
}

// factVisibleTo keeps facts whose subject is owned by the country, whose
// status is public knowledge, or whose disclosing source belongs to it.
func factVisibleTo(f domain.Fact, country string, sources []domain.Source) bool {
	owner, _, _ := strings.Cut(f.Subject, ".")
	if owner == country {
		return true
	}
	if f.Status != "" && f.Status != "known" {
		return false
	}
	for _, src := range sources {
		if (src.ID == f.Ref || f.Ref != "" && src.ID == f.Ref) && src.Country == country {
			return true
		}
	}
	return false
}

func (s *Service) Public(ctx context.Context, tx pgx.Tx, r *jobs.Run, query string) (domain.Context, error) {
	if !PublicRun(r) {
		return domain.Context{}, ErrInvalid
	}
	w, err := s.snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Context{}, err
	}
	cat, codes := s.catalog(ctx, tx, r.Meta.Day)
	c := domain.Context{Version: s.Scenario.Version, Date: r.Meta.Day, State: w.At(r.Meta.Day), Entities: cat.Entities, Countries: codes, Places: cat.Places}
	ids := mentions(cat, query)
	if r.Meta.Country != "" {
		ids[r.Meta.Country] = true
	}
	battle := r.Job.Kind == bus.Battle
	var patterns []string
	if battle {
		// The battle digest serves the two bound sides only: their facts,
		// their reports and the objects they hold. The parties come from the
		// frozen round input (s.Battles.Input), never from the mutable
		// battle row; history travels separately through the round inputs
		// (A, B, unknown, overrides) and must not be duplicated here.
		round, err := s.Battles.Input(ctx, tx, r)
		if err != nil {
			return domain.Context{}, err
		}
		parties := []string{round.PartyA, round.PartyB}
		if round.PartyA == "" || round.PartyB == "" {
			return domain.Context{}, ErrInvalid
		}
		for _, p := range parties {
			ids[p] = true
		}
		patterns = namePatterns(cat, parties)
		c.State = s.battleState(w, c.State, r.Meta.Day, parties)
		if s.Scenario.Version == "training-1936-v1" {
			// The training map is the tutorial's fiction: its places and its
			// SC.* demo entries never travel into a battle digest.
			c.Places = nil
		}
	}
	// Preserve the last confirmed predecessor for each affected location
	// even if more than six incidental mentions followed it.
	previous := map[string]domain.Fact{}
	var required, related []string
	for _, f := range c.State {
		if f.Ref != "" {
			required = append(required, f.Ref)
		}
	}
	for _, f := range w.Facts {
		if f.Until == "" || f.Until > c.Date || f.Ref == "" {
			continue
		}
		area := f.Key == "control" || f.Key == "defense"
		owner, _, _ := strings.Cut(f.Subject, ".")
		if ids[f.Subject] || ids[owner] {
			related = append(related, f.Ref)
			if area && (f.Status == "" || f.Status == "known") && f.Until >= previous[f.Subject].Until {
				previous[f.Subject] = f
			}
		}
	}
	for _, f := range previous {
		required = append(required, f.Ref)
	}
	for _, f := range w.Reports {
		if f.Since <= c.Date && ids[f.Subject] {
			related = append(related, f.Ref)
		}
	}
	var rows []postgres.SourceRow
	if battle {
		rows, err = s.Repo.ContextBattleSources(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day,
			required, related, patterns)
	} else {
		rows, err = s.Repo.ContextSources(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day, strings.TrimSpace(query),
			required, related, namePatterns(cat, slices.Collect(maps.Keys(ids))), r.Meta.Country)
	}
	if err != nil {
		return domain.Context{}, err
	}
	c.Evidence = s.attachTagHints(ctx, tx, rows)
	return c, s.RecordPublic(ctx, tx, r, slices.Collect(maps.Keys(c.Allowed())))
}

// battleState keeps only what the two sides may see at the digest: real
// facts and reports of the parties and the objects they hold, with the
// training scenario's demo entries (SC.*) dropped. Reports keep their
// status, so a statement never reads as an installed fact.
func (s *Service) battleState(w domain.World, state []domain.Fact, day string, parties []string) []domain.Fact {
	training := s.Scenario.Version == "training-1936-v1"
	demo := func(f domain.Fact) bool {
		return strings.HasPrefix(f.Subject, "SC.") || training && strings.HasPrefix(f.Ref, "SC.")
	}
	party := map[string]bool{}
	for _, p := range parties {
		party[p] = true
	}
	inParty := func(value string) bool {
		for _, p := range strings.Split(value, ",") {
			if party[strings.TrimSpace(p)] {
				return true
			}
		}
		return false
	}
	controlled := map[string]bool{}
	for _, f := range state {
		if !demo(f) && f.Key == "control" && party[strings.TrimSpace(f.Value)] {
			controlled[f.Subject] = true
		}
	}
	related := func(f domain.Fact) bool {
		owner, _, _ := strings.Cut(f.Subject, ".")
		return party[owner] || party[f.Subject] || controlled[f.Subject] || f.Key == "parties" && inParty(f.Value)
	}
	var out []domain.Fact
	for _, f := range state {
		if !demo(f) && related(f) {
			out = append(out, f)
		}
	}
	for _, rp := range w.Reports {
		if rp.Since > day || rp.Until != "" && day >= rp.Until {
			continue
		}
		if !demo(rp) && related(rp) {
			out = append(out, rp)
		}
	}
	return out
}

func (s *Service) RecordPublic(ctx context.Context, tx pgx.Tx, r *jobs.Run, ids []string) error {
	return s.Repo.EvidencePut(ctx, tx, r.Job.JobId, r.Attempt, ids)
}

// prepare also passes the private round IDs here. Its entire public subset
// has already been registered by public; round grants stay ephemeral.
func (s *Service) Register(ctx context.Context, tx pgx.Tx, r *jobs.Run, ids []string) error {
	if r.Job.Kind == bus.Battle {
		return nil
	}
	return s.RecordPublic(ctx, tx, r, ids)
}

func (s *Service) evidenceAllowed(ctx context.Context, tx pgx.Tx, r *jobs.Run) (domain.Allowed, error) {
	a := domain.Allowed{}
	ids, err := s.Repo.EvidenceList(ctx, tx, r.Job.JobId, r.Attempt)
	if err != nil {
		return a, err
	}
	for _, id := range ids {
		a[id] = true
	}
	return a, nil
}

// Only result validation for the frozen battle may use input IDs. In
// particular, get_sources consults only the public registry above.
func (s *Service) Allowed(ctx context.Context, tx pgx.Tx, r *jobs.Run) (domain.Allowed, error) {
	a, err := s.evidenceAllowed(ctx, tx, r)
	if err != nil || r.Job.Kind != bus.Battle {
		return a, err
	}
	round, err := s.Battles.Input(ctx, tx, r)
	if err != nil {
		return nil, err
	}
	for _, group := range [][]domain.Source{round.A, round.B, round.Unknown, round.Overrides} {
		for _, src := range group {
			a[src.ID] = true
		}
	}
	return a, nil
}

func validTool(name string, args proto.Message) bool {
	if len(args.ProtoReflect().GetUnknown()) != 0 {
		return false
	}
	// Protobuf omits empty lists and nullable fields on the wire. Restore
	// [] / null before validating the same schema the model was given.
	raw, err := (protojson.MarshalOptions{EmitDefaultValues: true}).Marshal(args)
	if err != nil {
		return false
	}
	raw, err = domain.NormalizeToolArgs(name, raw)
	return err == nil && domain.Validate("tool_"+name, raw) == nil
}

func (s *Service) Tool(ctx context.Context, tx pgx.Tx, r *jobs.Run, q *pb.Read) ([]byte, error) {
	if !PublicRun(r) || q.GetScope() == nil || q.Scope.JobId != r.Job.JobId || q.Scope.AttemptId != r.Attempt ||
		!hmac.Equal(q.Scope.Grant, s.grant(r)) || len(q.ProtoReflect().GetUnknown()) != 0 || proto.Size(q) > bus.MaxPayload {
		return nil, ErrInvalid
	}
	if r.Code() != bus.OK || time.Now().UnixMilli() >= r.Job.ExpiresAtUnixMs {
		return nil, ErrStale
	}
	if q.GetPlans() != nil || q.GetRestrictions() != nil {
		if r.Job.Kind != bus.NPC || r.Meta.Country == "" {
			return nil, ErrInvalid
		}
		if q.GetRestrictions() != nil {
			return s.restrictions(ctx, tx, r)
		}
	}
	var page domain.Page
	var err error
	switch {
	case q.GetState() != nil && validTool("read_state", q.GetState()):
		page, err = s.readState(ctx, tx, r, q.GetState())
	case q.GetSearch() != nil && validTool("search_events", q.GetSearch()):
		page, err = s.readSearch(ctx, tx, r, q.GetSearch())
	case q.GetSources() != nil && validTool("get_sources", q.GetSources()):
		page, err = s.readSources(ctx, tx, r, q.GetSources())
	case q.GetPlans() != nil && validTool("read_plans", q.GetPlans()):
		page, err = s.readPlans(ctx, tx, r)
	case q.GetBattles() != nil && validTool("read_battles", q.GetBattles()):
		page, err = s.readBattles(ctx, tx, r, q.GetBattles())
	case q.GetGeography() != nil && validTool("read_map", q.GetGeography()):
		page, err = s.ReadMap(ctx, tx, r, q.GetGeography())
	default:
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(page)
	if err != nil || len(data) > 256<<10 {
		return nil, ErrInvalid
	}
	if err = s.RecordPublic(ctx, tx, r, slices.Collect(maps.Keys(page.Allowed()))); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *Service) readState(ctx context.Context, tx pgx.Tx, r *jobs.Run, q *pb.State) (domain.Page, error) {
	w, err := s.snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	cat, _ := s.catalog(ctx, tx, r.Meta.Day)
	want := map[string]bool{}
	for _, name := range q.Subjects {
		want[canonical(cat, name)] = true
	}
	keyAliases := map[string]string{
		"охрана": "defense", "оборона": "defense", "защита": "defense", "defense_state": "defense",
		"контроль": "control", "численность": "personnel", "люди": "personnel", "этап": "stage",
		"статус": "status", "стороны": "parties", "сторона": "parties", "договор": "status",
		"премьер": "prime_minister", "правительство": "prime_minister",
	}
	keys := map[string]bool{}
	for _, k := range q.Keys {
		if v, ok := keyAliases[strings.ToLower(k)]; ok {
			k = v
		}
		keys[k] = true
	}
	var items []domain.Fact
	for _, f := range w.At(r.Meta.Day) {
		owner, _, _ := strings.Cut(f.Subject, ".")
		if (want[f.Subject] || want[owner]) && (len(keys) == 0 || keys[f.Key]) {
			items = append(items, f)
		}
	}
	return domain.Page{State: items}, nil
}

// Offsets are stable inside an immutable snapshot. The token carries only an
// offset and a MAC, never the scope, input text or a Telegram identifier.
func (s *Service) searchCursor(r *jobs.Run, q *pb.Search, offset uint32) string {
	data := binary.BigEndian.AppendUint32(nil, offset)
	mac := hmac.New(sha256.New, s.Key[:])
	mac.Write(data)
	_, _ = fmt.Fprintf(mac, "search:%s:%s:%d:%s:%q:%q", r.Job.JobId, r.Attempt, r.Job.Expected.Snapshot, r.Meta.Day, q.Query, q.Entities)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(data))
}

func (s *Service) readSearch(ctx context.Context, tx pgx.Tx, r *jobs.Run, q *pb.Search) (domain.Page, error) {
	if strings.TrimSpace(q.Query) == "" {
		return domain.Page{}, ErrInvalid
	}
	var offset uint32
	if q.Cursor != nil {
		raw, err := base64.RawURLEncoding.DecodeString(*q.Cursor)
		if err != nil || len(raw) != 4+sha256.Size {
			return domain.Page{}, ErrInvalid
		}
		offset = binary.BigEndian.Uint32(raw)
		if !hmac.Equal([]byte(s.searchCursor(r, q, offset)), []byte(*q.Cursor)) {
			return domain.Page{}, ErrInvalid
		}
	}
	cat, _ := s.catalog(ctx, tx, r.Meta.Day)
	var names []string
	if id, ok := cat.Resolve(q.Query); ok {
		names = namePatterns(cat, []string{id})
	}
	items, err := s.Repo.SearchSources(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day,
		q.Query, names, namePatterns(cat, q.Entities), offset)
	if err != nil {
		return domain.Page{}, err
	}
	page := domain.Page{Sources: rowsToSources(items)}
	if len(items) > 10 {
		page.Sources = rowsToSources(items[:10])
		next := s.searchCursor(r, q, offset+10)
		page.Next = &next
	}
	return page, nil
}

func (s *Service) readSources(ctx context.Context, tx pgx.Tx, r *jobs.Run, q *pb.Sources) (domain.Page, error) {
	// Allowed (not evidenceAllowed alone): for a battle it also carries the
	// frozen round input IDs, so the model can re-read a real public event
	// of this battle by ID. The snapshot registry still filters private or
	// unknown revisions; a granted ID absent from the snapshot returns nothing.
	a, err := s.Allowed(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	var ids []string
	for _, id := range q.Ids {
		if a[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return domain.Page{}, nil
	}
	sources, err := s.Repo.SourcesByID(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day, ids)
	if err != nil {
		return domain.Page{}, err
	}
	page := domain.Page{Sources: rowsToSources(sources)}
	for _, f := range s.Scenario.Initial().At(r.Meta.Day) {
		if slices.Contains(ids, f.Ref) {
			page.Sources = append(page.Sources, domain.Source{ID: f.Ref, Text: f.Quote, Date: f.Since})
		}
	}
	cata, _ := s.catalog(ctx, tx, r.Meta.Day)
	for _, p := range cata.Places {
		if slices.Contains(ids, p.ID) {
			page.Places = append(page.Places, p)
		}
	}
	return page, nil
}

func (s *Service) readPlans(ctx context.Context, tx pgx.Tx, r *jobs.Run) (domain.Page, error) {
	country := r.Meta.Country
	w, err := s.snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	state := w.At(r.Meta.Day)
	shared, closed := map[string]bool{}, map[string]bool{}
	for _, f := range state {
		switch f.Key {
		case "parties":
			for _, party := range strings.Split(f.Value, ",") {
				if strings.TrimSpace(party) == country {
					shared[f.Subject] = true
				}
			}
		case "stage", "status":
			closed[f.Subject] = f.Value == "completed" || f.Value == "ended" || f.Value == "revoked"
		}
	}
	var items []domain.Fact
	for _, f := range state {
		owner, _, _ := strings.Cut(f.Subject, ".")
		if closed[f.Subject] || owner != country && !shared[f.Subject] {
			continue
		}
		switch f.Key {
		case "stage", "promised_by", "policy", "parties", "status":
			items = append(items, f)
		}
	}
	return domain.Page{State: items}, nil
}

func (s *Service) readBattles(ctx context.Context, tx pgx.Tx, r *jobs.Run, q *pb.Battles) (domain.Page, error) {
	names := slices.Clone(q.Parties)
	if region := strings.TrimSpace(q.GetRegion()); region != "" {
		names = append(names, region)
	}
	cat0, _ := s.catalog(ctx, tx, r.Meta.Day)
	items, err := s.Repo.BattleOutcomeSources(ctx, tx, int64(r.Job.Expected.Snapshot), r.Meta.Day,
		namePatterns(cat0, names), 6)
	return domain.Page{Sources: rowsToSources(items)}, err
}

func (s *Service) ReadMap(ctx context.Context, tx pgx.Tx, r *jobs.Run, q *pb.MapQuery) (domain.Page, error) {
	cat, _ := s.catalog(ctx, tx, r.Meta.Day)
	want := map[string]bool{}
	for _, name := range q.Places {
		want[canonical(cat, name)] = true
	}
	var page domain.Page
	for _, p := range cat.Places {
		if want[p.ID] {
			page.Places = append(page.Places, p)
		}
	}
	if len(page.Places) == 0 {
		return page, nil
	}
	w, err := s.snapshotWorld(ctx, tx, r)
	if err != nil {
		return domain.Page{}, err
	}
	for _, f := range w.At(r.Meta.Day) {
		if (f.Key == "control" || f.Key == "defense") && slices.ContainsFunc(page.Places, func(p domain.Place) bool { return p.ID == f.Subject }) {
			page.State = append(page.State, f)
		}
	}
	return page, nil
}

func (s *Service) restrictions(ctx context.Context, tx pgx.Tx, r *jobs.Run) ([]byte, error) {
	if r.Meta.Country == "" {
		return nil, ErrInvalid
	}
	rows, err := s.Repo.RestrictionsFor(ctx, tx, r.Meta.Day, r.Meta.Country)
	if err != nil {
		return nil, err
	}
	var out []domain.Source
	for _, x := range rows {
		out = append(out, domain.Source{ID: fmt.Sprintf("S%s.%d", strings.ReplaceAll(x.ID, "-", "")[:8], x.Rev), Text: x.Body, Country: r.Meta.Country, Date: r.Meta.Day})
	}
	return json.Marshal(domain.Page{Sources: out})
}
