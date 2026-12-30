// Dynamic country catalog and tag observation. Countries beyond the scenario
// seed live in country_title; tags are recorded with their source, and the
// automatic tag→country resolution never overwrites a manual assignment.
package postgres

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
)

// TitleRow is one country catalog entry.
type TitleRow struct {
	Code    string
	Title   string
	Aliases []string
	Legacy  bool
}

// ListTitles returns every catalog entry, scenario-seeded first by code.
func (r *Repo) ListTitles(ctx context.Context, tx pgx.Tx) ([]TitleRow, error) {
	rows, err := tx.Query(ctx, `select code, title, aliases, legacy from country_title order by code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TitleRow{}
	for rows.Next() {
		var t TitleRow
		if err := rows.Scan(&t.Code, &t.Title, &t.Aliases, &t.Legacy); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// countryCode derives a stable code from a title. Latin letters are kept
// uppercased; Cyrillic is transliterated; anything else is dropped. Two
// different titles normalizing to the same code merge into one entry.
func countryCode(title string) string {
	var cyr = map[rune]string{
		'А': "A", 'Б': "B", 'В': "V", 'Г': "G", 'Д': "D", 'Е': "E", 'Ж': "ZH",
		'З': "Z", 'И': "I", 'Й': "Y", 'К': "K", 'Л': "L", 'М': "M", 'Н': "N",
		'О': "O", 'П': "P", 'Р': "R", 'С': "S", 'Т': "T", 'У': "U", 'Ф': "F",
		'Х': "KH", 'Ц': "TS", 'Ч': "CH", 'Ш': "SH", 'Щ': "SHCH", 'Ъ': "", 'Ы': "Y",
		'Ь': "", 'Э': "E", 'Ю': "YU", 'Я': "YA",
	}
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(title)) {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			if v, ok := cyr[r]; ok {
				b.WriteString(v)
			}
		}
	}
	code := b.String()
	if code == "" {
		return ""
	}
	if len(code) > 16 {
		code = code[:16]
	}
	return code
}

// UpsertTitleCode inserts or updates a catalog entry with an explicit code
// (the dictionary path keeps historical codes stable, e.g. СССР→SU).
func (r *Repo) UpsertTitleCode(ctx context.Context, tx pgx.Tx, code, title string, legacy bool) error {
	title = strings.TrimSpace(title)
	code = strings.TrimSpace(strings.ToUpper(code))
	if title == "" || code == "" {
		return pgx.ErrNoRows
	}
	_, err := tx.Exec(ctx, `insert into country_title(code,title,legacy) values($1,$2,$3)
		on conflict (code) do update set title=excluded.title, updated_at=now()`,
		code, title, legacy)
	return err
}

// UpsertTitle creates or renames a country entry and returns the code. A
// title that normalizes to an existing code updates that entry's title.
func (r *Repo) UpsertTitle(ctx context.Context, tx pgx.Tx, title string, legacy bool) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", pgx.ErrNoRows
	}
	code := countryCode(title)
	if code == "" {
		return "", pgx.ErrNoRows
	}
	_, err := tx.Exec(ctx, `insert into country_title(code,title,legacy) values($1,$2,$3)
		on conflict (code) do update set title=excluded.title, updated_at=now()`,
		code, title, legacy)
	return code, err
}

// DeleteTitle removes a host-created entry together with its game country
// row, so no orphan active NPC or assignable code remains. Scenario seeds
// stay.
func (r *Repo) DeleteTitle(ctx context.Context, tx pgx.Tx, code string) error {
	if _, err := tx.Exec(ctx, `update country set npc_enabled=false, npc_order=null
		where game_id=1 and code=$1 and code in (select code from country_title where legacy)`, code); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `delete from country where game_id=1 and code=$1
		and code in (select code from country_title where legacy) and player_id is null`, code)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `delete from country_title where code=$1 and legacy`, code)
	return err
}

// BackfillTitles fills the catalog with the countries already present in the
// game table (scenario seeds and previous assignments), so the web editor
// shows and renames them uniformly.
func (r *Repo) BackfillTitles(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `insert into country_title(code,title,legacy)
		select c.code, c.title, false from country c
		where c.game_id=1
		on conflict (code) do nothing`)
	return err
}

// RecordTag stores an observed tag with its source, bumping last_seen. The
// historical tag of a message and the current getChatMember hint stay apart
// through their source values.
func (r *Repo) RecordTag(ctx context.Context, tx pgx.Tx, tag string, author int64, source string) error {
	return r.RecordTagNamed(ctx, tx, tag, author, "", source)
}

// RecordTagNamed stores an observed tag with the author's display name when
// the transport provides one.
func (r *Repo) RecordTagNamed(ctx context.Context, tx pgx.Tx, tag string, author int64, name, source string) error {
	if strings.TrimSpace(tag) == "" || author <= 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `insert into observed_tag(game_id,tag,author_id,source,author_name) values(1,$1,$2,$3,$4)
		on conflict (tag,author_id,source) do update set last_seen=now(),
			author_name=coalesce(nullif(excluded.author_name,''), observed_tag.author_name)`,
		tag, author, source, name)
	return err
}

// AuthorNames returns the latest display name per author.
func (r *Repo) AuthorNames(ctx context.Context, tx pgx.Tx) (map[int64]string, error) {
	rows, err := tx.Query(ctx, `select distinct on (author_id) author_id, coalesce(author_name,'') from observed_tag
		where author_name<>'' order by author_id, last_seen desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// AuthorTags returns every observed tag of one author, most recent first.
func (r *Repo) AuthorTags(ctx context.Context, q Pool, author int64) ([]TagObservation, error) {
	rows, err := q.Query(ctx, `select tag, source, first_seen, last_seen from observed_tag
		where author_id=$1 order by last_seen desc`, author)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TagObservation{}
	for rows.Next() {
		var o TagObservation
		if err := rows.Scan(&o.Tag, &o.Source, &o.FirstSeen, &o.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// TagObservation is one stored tag sighting.
type TagObservation struct {
	Tag       string
	Source    string
	FirstSeen time.Time
	LastSeen  time.Time
}

// TitleByTag resolves a country code from an observed tag by matching the tag
// against titles and aliases. Only unambiguous matches produce a code: an
// arbitrary title or a tag matching several entries stays unresolved.
func (r *Repo) TitleByTag(ctx context.Context, tx pgx.Tx, tag string) (string, error) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return "", nil
	}
	rows, err := tx.Query(ctx, `select code from country_title
		where lower(title)=lower($1) or $1=any(aliases)
		order by legacy, code limit 2`, tag)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var codes []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return "", err
		}
		codes = append(codes, code)
	}
	if len(codes) != 1 {
		// No match or ambiguous: the host decides.
		return "", nil
	}
	return codes[0], nil
}

// SetManualTag stores a host-confirmed tag→country binding and marks it
// manual, so the automatic resolution never overwrites it.
func (r *Repo) SetManualTag(ctx context.Context, tx pgx.Tx, tag, country string, player, setBy int64) error {
	// One active binding per player and per tag: the manual fix replaces the
	// author's previous binding (auto or manual) as well.
	_, err := tx.Exec(ctx, `update player_tag set active=false
		where game_id=1 and active and (tag=$1 or player_id=$2)`, tag, player)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into player_tag(game_id,tag,player_id,country,author_id,set_by,active,source,manual)
		values(1,$1,$2,$3,$4,$5,true,'manual',true)`, tag, player, country, player, setBy)
	return err
}

// AutoTagCountry binds an author to a country from their observed tag unless
// a manual assignment already exists for the tag or the author. Returns the
// code applied, empty when skipped.
// AutoTagCountry binds an author to a country from their observed tag and
// makes the binding real for the game: the author becomes the country owner
// (country.player_id with npc_order cleared, prepared NPC slots cancelled,
// config bumped — the same effects as a manual /assign), so the scheduler
// stops NPC posts for the recognized country. Protections:
//
//   - a manual binding of this author wins outright;
//   - a tag historically bound to another author is never captured;
//   - a country already owned by another player is never captured;
//   - a repeated post with the same tag is idempotent: no new rows, no slot
//     churn.
//
// Returns the applied code, empty when the binding was skipped.
func (r *Repo) AutoTagCountry(ctx context.Context, tx pgx.Tx, author int64, tag, country string) (string, error) {
	if country == "" || author <= 0 {
		return "", nil
	}
	// A manual binding of this author wins outright.
	var manual bool
	err := tx.QueryRow(ctx, `select exists(
		select 1 from player_tag where game_id=1 and player_id=$1 and active and manual)`,
		author).Scan(&manual)
	if err != nil || manual {
		return "", err
	}
	// A tag historically bound to another author is never captured. Rows
	// without an owner (model suggestions) do not block anyone.
	var taken bool
	err = tx.QueryRow(ctx, `select exists(
		select 1 from player_tag where game_id=1 and tag=$1 and player_id>0 and player_id<>$2)`,
		tag, author).Scan(&taken)
	if err != nil || taken {
		return "", err
	}
	// A country owned by another player is never captured.
	var owner int64
	err = tx.QueryRow(ctx, `select coalesce(player_id,0) from country where game_id=1 and code=$1`,
		country).Scan(&owner)
	if err != nil {
		return "", err
	}
	if owner != 0 && owner != author {
		return "", nil
	}
	// Already bound to the same tag and country: idempotent, nothing to do.
	var exists bool
	err = tx.QueryRow(ctx, `select exists(
		select 1 from player_tag where game_id=1 and tag=$1 and player_id=$2
		and country=$3 and active and source='auto')`,
		tag, author, country).Scan(&exists)
	if err != nil || exists {
		return country, err
	}
	// Re-bind: deactivate the author's previous automatic bindings (a tag
	// change moves the automatic country) and deactivate any other auto
	// binding of the same tag. Manual rows stay untouched.
	_, err = tx.Exec(ctx, `update player_tag set active=false
		where game_id=1 and active and not manual and (player_id=$1 or tag=$2)`,
		author, tag)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `insert into player_tag(game_id,tag,player_id,country,author_id,set_by,active,source,manual)
		values(1,$1,$2,$3,$2,0,true,'auto',false)`, tag, author, country)
	if err != nil {
		return "", err
	}
	// Make the binding real: the scheduler reads country.player_id. The
	// npc_order cleanup, slot cancellation and config bump mirror /assign.
	if _, err := tx.Exec(ctx, `update country set player_id=$2, npc_order=null
		where game_id=1 and code=$1 and (player_id is null or player_id=$2)`,
		country, author); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `update npc_slot set status='cancelled'
		where game_id=1 and country_code=$1 and status in ('waiting','prepared')`, country); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`); err != nil {
		return "", err
	}
	return country, nil
}

// EnsureCountryRow registers a catalog code in the game's country table with
// no owner, no NPC order and NPC disabled.
func (r *Repo) EnsureCountryRow(ctx context.Context, tx pgx.Tx, code, title string) error {
	_, err := tx.Exec(ctx, `insert into country(game_id,code,title,npc_enabled)
		values(1,$1,$2,false) on conflict (game_id,code) do update set title=excluded.title`,
		code, title)
	return err
}

// RenameTitle updates a catalog entry's title.
func (r *Repo) RenameTitle(ctx context.Context, tx pgx.Tx, code, title string) error {
	_, err := tx.Exec(ctx, `update country_title set title=$2, updated_at=now() where code=$1`, code, title)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update country set title=$2 where game_id=1 and code=$1`, code, title)
	return err
}

// StoreLLMCall stores one journal record. The attempt id is unique: a
// re-delivered identical record is dropped, and a finish (or any newer
// outcome) overwrites an earlier incomplete start, never the other way
// around — begin→finish→repeat begin keeps the final outcome.
func (r *Repo) StoreLLMCall(ctx context.Context, tx pgx.Tx, id string, started time.Time, finished *time.Time,
	model, stage, task, status string, httpStatus int, reqBody, respBody, errMsg string,
	tokensIn, tokensOut int, cost *float64, durationMS int, reqParts, respParts int,
	traceID, toolCallID, toolName, parentAttemptID string) error {
	if finished != nil {
		// Finish (or any terminal outcome) always wins.
		_, err := tx.Exec(ctx, `insert into llm_call(attempt_id,started_at,finished_at,model,stage,task,status,http_status,
				request_body,response_body,error,tokens_in,tokens_out,cost_usd,duration_ms,request_parts,response_parts,
				trace_id,tool_call_id,tool_name,parent_attempt_id)
			values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
			on conflict (attempt_id) do update set started_at=excluded.started_at, finished_at=excluded.finished_at,
				model=excluded.model, stage=excluded.stage, task=excluded.task, status=excluded.status,
				http_status=excluded.http_status, request_body=excluded.request_body,
				response_body=excluded.response_body, error=excluded.error, tokens_in=excluded.tokens_in,
				tokens_out=excluded.tokens_out, cost_usd=excluded.cost_usd, duration_ms=excluded.duration_ms,
				request_parts=excluded.request_parts, response_parts=excluded.response_parts,
				trace_id=excluded.trace_id, tool_call_id=excluded.tool_call_id,
				tool_name=excluded.tool_name, parent_attempt_id=excluded.parent_attempt_id`,
			id, started, finished, model, stage, task, status, httpStatus,
			reqBody, respBody, errMsg, tokensIn, tokensOut, cost, durationMS, reqParts, respParts,
			traceID, toolCallID, toolName, parentAttemptID)
		return err
	}
	// A start record only fills a gap: it never overrides a real outcome.
	_, err := tx.Exec(ctx, `insert into llm_call(attempt_id,started_at,finished_at,model,stage,task,status,http_status,
			request_body,response_body,error,tokens_in,tokens_out,cost_usd,duration_ms,request_parts,response_parts,
			trace_id,tool_call_id,tool_name,parent_attempt_id)
		values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		on conflict (attempt_id) do nothing`,
		id, started, finished, model, stage, task, status, httpStatus,
		reqBody, respBody, errMsg, tokensIn, tokensOut, cost, durationMS, reqParts, respParts,
		traceID, toolCallID, toolName, parentAttemptID)
	return err
}

// LLMCallRow is a list view: no bodies, only the row metadata. The agent
// timeline linkage (trace, tool identity, parent attempt) and the job join
// (status, extract message id) are optional and empty when not applicable.
type LLMCallRow struct {
	AttemptID  string    `json:"attempt_id"`
	StartedAt  time.Time `json:"started_at"`
	Model      string    `json:"model"`
	Stage      string    `json:"stage"`
	Task       string    `json:"task"`
	Status     string    `json:"status"`
	HTTPStatus int       `json:"http_status"`
	TokensIn   int       `json:"tokens_in"`
	TokensOut  int       `json:"tokens_out"`
	CostUSD    *float64  `json:"cost_usd"`
	DurationMS int       `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
	TraceID    string    `json:"trace_id,omitempty"`
	ToolCallID string    `json:"tool_call_id,omitempty"`
	ToolName   string    `json:"tool_name,omitempty"`
	// The HTTP attempt whose response carried this tool call.
	ParentAttemptID string `json:"parent_attempt_id,omitempty"`
	// job.status when the trace resolves to a job, else empty.
	JobStatus string `json:"job_status,omitempty"`
	// The message id of an extract job input (input_id "E<msg>.<rev>").
	MsgID *int64 `json:"msg_id,omitempty"`
}

// listLLMCallsColumns is the shared projection of the list and the detail
// query: the job join resolves the task status and, for extract jobs, the
// message id from the dedup reference (input_id is the question input key,
// not the message reference). Telegram message ids may be negative.
const listLLMCallsColumns = `c.attempt_id,c.started_at,c.model,c.stage,c.task,c.status,coalesce(c.http_status,0),
		c.tokens_in,c.tokens_out,c.cost_usd,c.duration_ms,c.error,
		c.trace_id,c.tool_call_id,c.tool_name,c.parent_attempt_id,
		coalesce(j.status::text,''),
		case when j.kind='extract' then (regexp_match(j.dedup, '^E(-?[0-9]+)\.'))[1]::bigint end`

const listLLMCallsFrom = `from llm_call c left join job j on j.id::text = c.trace_id`

func scanLLMCallRow(row scanner, into *LLMCallRow) error {
	return row.Scan(&into.AttemptID, &into.StartedAt, &into.Model, &into.Stage, &into.Task,
		&into.Status, &into.HTTPStatus, &into.TokensIn, &into.TokensOut, &into.CostUSD,
		&into.DurationMS, &into.Error, &into.TraceID, &into.ToolCallID, &into.ToolName,
		&into.ParentAttemptID, &into.JobStatus, &into.MsgID)
}

// scanner is the row interface shared by pgx query rows and query-row.
type scanner interface{ Scan(dest ...any) error }

// ListLLMCalls returns rows newest first with filters and pagination.
func (r *Repo) ListLLMCalls(ctx context.Context, q Pool, from, to time.Time, stage, task, status, traceID string, limit, offset int) ([]LLMCallRow, error) {
	rows, err := q.Query(ctx, `select `+listLLMCallsColumns+` `+listLLMCallsFrom+`
		where ($1::timestamptz is null or c.started_at>=$1)
			and ($2::timestamptz is null or c.started_at<=$2)
			and ($3='' or c.stage=$3)
			and ($4='' or c.task=$4)
			and ($5='' or c.status=$5)
			and ($6='' or c.trace_id=$6)
		order by c.started_at desc limit $7 offset $8`,
		nullableTS(from), nullableTS(to), stage, task, status, traceID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LLMCallRow{}
	for rows.Next() {
		var row LLMCallRow
		if err := scanLLMCallRow(rows, &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func nullableTS(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// LLMCallFull is one record with full bodies for the detail view. The part
// counts are the expected numbers from the metadata head; 0 means the body
// travels whole inside the row.
type LLMCallFull struct {
	LLMCallRow
	RequestBody   string     `json:"request_body"`
	ResponseBody  string     `json:"response_body"`
	StartedAt     time.Time  `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	requestParts  int
	responseParts int
}

// GetLLMCall returns one full record with its expected part counts.
func (r *Repo) GetLLMCall(ctx context.Context, q Pool, id string) (LLMCallFull, error) {
	var c LLMCallFull
	err := q.QueryRow(ctx, `select `+listLLMCallsColumns+`,
			c.request_body,c.response_body,c.finished_at,c.request_parts,c.response_parts
		`+listLLMCallsFrom+` where c.attempt_id=$1`, id).
		Scan(&c.AttemptID, &c.StartedAt, &c.Model, &c.Stage, &c.Task,
			&c.Status, &c.HTTPStatus, &c.TokensIn, &c.TokensOut, &c.CostUSD,
			&c.DurationMS, &c.Error, &c.TraceID, &c.ToolCallID, &c.ToolName,
			&c.ParentAttemptID, &c.JobStatus, &c.MsgID,
			&c.RequestBody, &c.ResponseBody, &c.FinishedAt, &c.requestParts, &c.responseParts)
	return c, err
}

// ExpectedParts returns the expected part counts of both body fields.
func (c LLMCallFull) ExpectedParts() (req, resp int) { return c.requestParts, c.responseParts }

// StoreLLMCallPart stores one body chunk. Re-delivery is a no-op.
func (r *Repo) StoreLLMCallPart(ctx context.Context, tx pgx.Tx, id, field string, part int, text string) error {
	_, err := tx.Exec(ctx, `insert into llm_call_part(attempt_id,field,part,text) values($1,$2,$3,$4)
		on conflict (attempt_id,field,part) do nothing`, id, field, part, text)
	return err
}

// LLMCallPartRow is one stored body chunk.
type LLMCallPartRow struct {
	Part int
	Text string
}

// LLMCallParts returns the chunks of one body field in part order.
func (r *Repo) LLMCallParts(ctx context.Context, q Pool, id, field string) ([]LLMCallPartRow, error) {
	rows, err := q.Query(ctx, `select part,text from llm_call_part where attempt_id=$1 and field=$2 order by part`, id, field)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LLMCallPartRow
	for rows.Next() {
		var p LLMCallPartRow
		if err := rows.Scan(&p.Part, &p.Text); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AuthorCountry returns the country currently bound to the author.
func (r *Repo) AuthorCountry(ctx context.Context, tx pgx.Tx, author int64) (string, error) {
	var country string
	err := tx.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and player_id=$1 and active order by set_at desc limit 1`, author).Scan(&country)
	if err != nil {
		return "", err
	}
	return country, nil
}

// ManualBinding returns the country of the author's own manual binding.
// A manual label of another author never spills over. Empty when automation
// may act.
func (r *Repo) ManualBinding(ctx context.Context, tx pgx.Tx, author int64, tag string) (string, error) {
	var country string
	err := tx.QueryRow(ctx, `select coalesce(country,'') from player_tag
		where game_id=1 and manual and active and player_id=$1
		order by set_at desc limit 1`, author).Scan(&country)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return country, nil
}

// NPCEnabledCodes lists the countries currently hosting the network.
func (r *Repo) NPCEnabledCodes(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `select code from country where game_id=1 and npc_enabled order by code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	return out, rows.Err()
}

// CountryOwner returns the current owner of a country, 0 when free.
func (r *Repo) CountryOwner(ctx context.Context, tx pgx.Tx, code string) (int64, error) {
	var owner int64
	err := tx.QueryRow(ctx, `select coalesce(player_id,0) from country
		where game_id=1 and code=$1`, code).Scan(&owner)
	return owner, err
}

// LatestRevision returns the newest revision of one message.
func (r *Repo) LatestRevision(ctx context.Context, tx pgx.Tx, msg int64) (int64, error) {
	var rev int64
	err := tx.QueryRow(ctx, `select rev from pub_revision where game_id=1 and msg_id=$1 order by rev desc limit 1`, msg).Scan(&rev)
	return rev, err
}

// SetPostCountries replaces the affected-country binding of one revision.
// Manual host rows (source='host') survive every recompute: a re-run of an
// empty parse clears the stale effect and author rows but never the host
// binding, and a recomputed row never overwrites an existing host one.
func (r *Repo) SetPostCountries(ctx context.Context, tx pgx.Tx, msg, rev int64, codes map[string]string) error {
	_, err := tx.Exec(ctx, `delete from post_country where game_id=1 and msg_id=$1 and rev=$2 and source <> 'host'`, msg, rev)
	if err != nil {
		return err
	}
	for code, source := range codes {
		if _, err := tx.Exec(ctx, `insert into post_country(game_id,msg_id,rev,code,source) values(1,$1,$2,$3,$4)
			on conflict (msg_id,rev,code) do update set source=case when post_country.source='host' then 'host' else excluded.source end`, msg, rev, code, source); err != nil {
			return err
		}
	}
	return err
}

// CopyPostCountries carries the manual host bindings of one revision onto
// the next one; author and effect rows are recomputed by the new revision's
// own extraction.
func (r *Repo) CopyPostCountries(ctx context.Context, tx pgx.Tx, msg, fromRev, toRev int64) error {
	_, err := tx.Exec(ctx, `insert into post_country(game_id,msg_id,rev,code,source)
		select game_id,msg_id,$3,code,source from post_country
		where game_id=1 and msg_id=$1 and rev=$2 and source='host'
		on conflict (msg_id,rev,code) do nothing`, msg, fromRev, toRev)
	return err
}

// PostCountries lists the affected countries of one revision.
func (r *Repo) PostCountries(ctx context.Context, tx pgx.Tx, msg, rev int64) ([]string, error) {
	rows, err := tx.Query(ctx, `select code from post_country where game_id=1 and msg_id=$1 and rev=$2 order by code`, msg, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	return out, rows.Err()
}

// ParseStatusByMsg returns the latest extract-job status per message id.
func (r *Repo) ParseStatusByMsg(ctx context.Context, q Pool) (map[string]string, error) {
	rows, err := q.Query(ctx, `select distinct on ((meta->>'Msg')::bigint, (meta->>'Rev')::bigint)
		(meta->>'Msg')::bigint, status from job where kind='extract'
		order by (meta->>'Msg')::bigint, (meta->>'Rev')::bigint, created_at desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var msg int64
		var status string
		if err := rows.Scan(&msg, &status); err != nil {
			return nil, err
		}
		out[fmtInt(msg)] = status
	}
	return out, rows.Err()
}

func fmtInt(v int64) string {
	return strconv.FormatInt(v, 10)
}

// AllCountryCodes lists every country code known to the game.
func (r *Repo) AllCountryCodes(ctx context.Context, q Pool) ([]string, error) {
	rows, err := q.Query(ctx, `select code from country where game_id=1 order by code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out = append(out, code)
	}
	return out, rows.Err()
}

// AddAlias records another spelling of a country, so later resolutions find
// the same entry.
func (r *Repo) AddAlias(ctx context.Context, tx pgx.Tx, code, alias string) error {
	_, err := tx.Exec(ctx, `update country_title set aliases=array_append(aliases,$2), updated_at=now()
		where code=$1 and not ($2=any(aliases))`, code, alias)
	return err
}

// ReleaseCountry frees a country from its player: the owner is cleared, all
// active tag bindings of the former owner are deactivated, prepared NPC
// slots are cancelled and the config revision is bumped so every scheduler
// picks up the change immediately. The country stays assignable and can be
// re-assigned or enabled as NPC afterwards.
func (r *Repo) ReleaseCountry(ctx context.Context, tx pgx.Tx, code string) (int64, error) {
	var former int64
	err := tx.QueryRow(ctx, `select coalesce(player_id,0) from country
		where game_id=1 and code=$1 for update`, code).Scan(&former)
	if err != nil {
		return 0, err
	}
	if former == 0 {
		return 0, nil
	}
	if _, err := tx.Exec(ctx, `update country set player_id=null where game_id=1 and code=$1`, code); err != nil {
		return former, err
	}
	if _, err := tx.Exec(ctx, `update player_tag set active=false
		where game_id=1 and player_id=$1 and country=$2`, former, code); err != nil {
		return former, err
	}
	if _, err := tx.Exec(ctx, `update npc_slot set status='cancelled'
		where game_id=1 and country_code=$1 and status in ('waiting','prepared')`, code); err != nil {
		return former, err
	}
	if _, err := tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`); err != nil {
		return former, err
	}
	audit.CountryRelease(code, former)
	return former, nil
}
