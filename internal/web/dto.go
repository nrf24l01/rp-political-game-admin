package web

import "time"

// EventRow is one stored public event revision shown in the overview and
// chronicle screens.
type EventRow struct {
	MsgID     int64     `json:"msg_id"`
	Rev       int       `json:"rev"`
	Day       string    `json:"day"`
	PostedAt  time.Time `json:"posted_at"`
	Country   string    `json:"country"`
	Origin    string    `json:"origin"`
	Body      string    `json:"body"`
	AuthorID  int64     `json:"author_id"`
	SenderTag string    `json:"sender_tag"`
	// Affected lists the countries bound to this revision (author + effects).
	Affected string `json:"affected"`
	// ExtractFailed marks the latest revision whose extraction failed at the
	// current generation; the host can requeue it.
	ExtractFailed bool `json:"extract_failed"`
	// Version is the optimistic action token: the game generation the row
	// was read at. Every action request must carry it back.
	Version int64 `json:"version"`
	// Processing marks a revision whose extract job is pending or active at
	// the current generation.
	Processing bool `json:"processing"`
	// ExtractError is the stored provider error of the failed extract.
	ExtractError string `json:"extract_error,omitempty"`
	// Effects is the parse result: one accepted extraction per entry,
	// Unresolved lists the quotes the model refused to decide.
	Effects    []Effect `json:"effects"`
	Unresolved []string `json:"unresolved"`
}

// Effect is one accepted extraction of the event's parse.
type Effect struct {
	Subject string `json:"subject"`
	Key     string `json:"key"`
	Op      string `json:"op"`
	Value   string `json:"value"`
}

// EventActionRequest is one chronicle action from the panel: edit (a new
// revision), delete (a void revision) or reprocess (the current revision goes
// back to the model). Version is the optimistic token: the game generation
// the host saw; Rev must be the latest revision of the event.
type EventActionRequest struct {
	Action  string `json:"action"`
	MsgID   int64  `json:"msg_id"`
	Rev     int    `json:"rev"`
	Version int64  `json:"version"`
	Day     string `json:"day"`
	Body    string `json:"body"`
}

// RetryExtractRequest names one event revision whose failed extraction the
// host wants back in the queue.
type RetryExtractRequest struct {
	MsgID int64 `json:"msg_id"`
	Rev   int   `json:"rev"`
}

// KnowledgeReextractRequest names one country whose completely unsolved
// extracts the host wants to re-run after a model fix. Version is the
// optimistic token: the current game generation as seen by the host.
type KnowledgeReextractRequest struct {
	Version int64  `json:"version"`
	Country string `json:"country"`
}

// WarRow is one conflict of the read-only wars screen: the newest round with
// its parties, the state of the last calculation and the final result of a
// closed war.
type WarRow struct {
	Thread     int64  `json:"thread"`
	Title      string `json:"title"`
	No         int64  `json:"no"`
	Round      int64  `json:"round"`
	PartyA     string `json:"party_a"`
	PartyB     string `json:"party_b"`
	Status     string `json:"status"`
	CalcDay    string `json:"calc_day,omitempty"`
	CalcStatus string `json:"calc_status,omitempty"`
	Result     string `json:"result,omitempty"`
}

// WarInput is one event of the war shown in the detail: the stored input
// row with the author country and the parse result of the current
// revision. The side follows the author at intake; affected (target)
// countries never change it.
type WarInput struct {
	Side       string   `json:"side"`
	Body       string   `json:"body"`
	Day        string   `json:"day"`
	Msg        int64    `json:"msg"`
	Rev        int64    `json:"rev"`
	Part       int      `json:"part"`
	Round      int64    `json:"round"`
	Country    string   `json:"country,omitempty"`
	Effects    []Effect `json:"effects"`
	Unresolved []string `json:"unresolved"`
}

// WarDetail is the expanded view of one conflict.
type WarDetail struct {
	Thread     int64          `json:"thread"`
	Title      string         `json:"title"`
	No         int64          `json:"no"`
	Round      int64          `json:"round"`
	PartyA     string         `json:"party_a"`
	PartyB     string         `json:"party_b"`
	Status     string         `json:"status"`
	GameDay    string         `json:"game_day"`
	CalcDay    string         `json:"calc_day,omitempty"`
	CalcStatus string         `json:"calc_status,omitempty"`
	Inputs     []WarInput     `json:"inputs"`
	Frozen     []WarInput     `json:"frozen"`
	Calc       map[string]any `json:"calc,omitempty"`
	RawCalc    string         `json:"raw_calc,omitempty"`
	Result     string         `json:"result,omitempty"`
	// Decision is the unified host-facing verdict text rendered from the
	// latest accepted calculation: the exact header, the outcome by the
	// pinned sides' catalog names and a short explanation.
	Decision string `json:"decision,omitempty"`
	// DecisionHidden marks that a draft exists but belongs to another
	// host: the viewer gets the public status only.
	DecisionHidden bool `json:"decision_hidden,omitempty"`
}

// Player is one author seen in public posts, with the historical tag known at
// their latest message and the current binding state.
type Player struct {
	Author    int64     `json:"author"`
	Name      string    `json:"name"`
	Tag       string    `json:"tag"`
	Country   string    `json:"country"`
	Posts     int64     `json:"posts"`
	LastSeen  time.Time `json:"last_seen"`
	Bound     bool      `json:"bound"`
	Manual    bool      `json:"manual"`
	Countries int       `json:"countries"`
}

// Binding is one active tag→country binding.
type Binding struct {
	Tag     string `json:"tag"`
	Country string `json:"country"`
	Player  int64  `json:"player"`
}

// CountryTitle is one editable country catalog entry.
type CountryTitle struct {
	Code    string   `json:"code"`
	Title   string   `json:"title"`
	Aliases []string `json:"aliases"`
	Legacy  bool     `json:"legacy"`
}
