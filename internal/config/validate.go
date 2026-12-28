package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// Game is the settings of the game process. It contains no fields that only
// the engine or the database needs.
type Game struct {
	Admin         int64
	BotID         int64
	Token         Secret
	TZ            string
	Cycles        []string
	Step          time.Duration
	Window        time.Duration
	Buffer        time.Duration
	Scenario      string
	BaseURL       string
	LogLevel      string
	Reactions     bool
	NPCCountries  []string
	BotHTTPActive bool
	// Admins lists additional trusted hosts (telegram.admin_user_ids); the
	// primary owner Admin is implicit.
	Admins []int64

	// Web UI settings. WebEnabled is true only with credentials.
	WebEnabled    bool
	WebLogin      string
	WebPassword   Secret
	WebAddr       string
	WebSessionTTL time.Duration
	// WebUsers lists extra panel accounts. Login/Password are the primary
	// account, bound to Admin.
	WebUsers []WebAccount
}

// WebAccount is one resolved panel account. TelegramID links it to a trusted
// Telegram host for audit; 0 means the primary owner.
type WebAccount struct {
	Login      string
	Password   Secret
	TelegramID int64
}

// AdminIDs returns the trusted hosts: the primary owner plus every listed
// additional ID. Deduplicated, ordered primary-first.
func (g Game) AdminIDs() []int64 {
	out := []int64{g.Admin}
	for _, id := range g.Admins {
		if id != g.Admin && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// IsAdmin reports whether the user is a trusted host.
func (g Game) IsAdmin(user int64) bool { return slices.Contains(g.AdminIDs(), user) }

// ForGame validates only the settings the game process needs. A missing LLM key
// never prevents game startup: original events must be stored regardless.
func ForGame(f *File) (Game, error) {
	var c Game
	if f.Telegram.AdminUserID <= 0 {
		return c, &Error{Code: "config.required", Field: "telegram.admin_user_id", Hint: "put your numeric Telegram ID"}
	}
	// Additional trusted hosts must be real ids and must not duplicate the
	// primary owner; the primary one is implicit and stays in game.admin_user.
	seen := map[int64]bool{f.Telegram.AdminUserID: true}
	for _, id := range f.Telegram.AdminUserIDs {
		if id <= 0 {
			return c, &Error{Code: "config.invalid", Field: "telegram.admin_user_ids", Hint: "ids must be positive Telegram user ids"}
		}
		if seen[id] {
			return c, &Error{Code: "config.invalid", Field: "telegram.admin_user_ids", Hint: "duplicate or equal to admin_user_id"}
		}
		seen[id] = true
		c.Admins = append(c.Admins, id)
	}
	botID, _, ok := BotParts(f.Telegram.BotToken)
	if !ok {
		return c, &Error{Code: "config.required", Field: "telegram.bot_token", Hint: "paste the BotFather token as <digits>:<secret>"}
	}
	if f.Game.Timezone == "" {
		return c, &Error{Code: "config.required", Field: "game.timezone", Hint: "an IANA name such as Europe/Moscow"}
	}
	if _, err := time.LoadLocation(f.Game.Timezone); err != nil {
		return c, &Error{Code: "config.invalid", Field: "game.timezone", Hint: "use an IANA name such as Europe/Moscow"}
	}
	if f.Game.ScenarioPath == "" {
		return c, &Error{Code: "config.required", Field: "game.scenario_path", Hint: "path to the scenario JSON inside the container"}
	}
	if err := validateSchedule(f.Schedule); err != nil {
		return c, err
	}
	// Legacy npc.countries is accepted but ignored: NPC countries live in
	// the database now. The field is validated for a clean config error.
	if err := validateNPC(f.NPC); err != nil {
		return c, err
	}
	u, err := url.Parse(f.Telegram.BaseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return c, &Error{Code: "config.invalid", Field: "telegram.base_url", Hint: "an absolute http(s) URL"}
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if u.Scheme != "https" && !local && !f.Telegram.AllowInsecureBaseURL {
		return c, &Error{Code: "config.invalid", Field: "telegram.base_url", Hint: "HTTPS is required except for a local test endpoint"}
	}
	admins := c.Admins
	c = Game{
		Admin: f.Telegram.AdminUserID, BotID: botID, Token: f.Telegram.BotToken,
		TZ: f.Game.Timezone, Cycles: append([]string{}, f.Schedule.Cycles...),
		Step: f.Schedule.Step.Std(), Window: f.Schedule.Window.Std(), Buffer: f.Schedule.TopicBufferTTL.Std(),
		Scenario: f.Game.ScenarioPath, BaseURL: f.Telegram.BaseURL, LogLevel: f.Logging.Level,
		Reactions: f.Telegram.Reactions,
	}
	c.Admins = admins
	w, err := webSettings(f, append([]int64{c.Admin}, c.Admins...))
	if err != nil {
		return c, err
	}
	c.WebEnabled, c.WebLogin, c.WebPassword, c.WebAddr, c.WebSessionTTL =
		w.enabled, w.login, w.password, w.addr, w.ttl
	c.WebUsers = w.users
	if f.NPC.Countries != nil {
		c.NPCCountries = append([]string{}, f.NPC.Countries...)
	}
	return c, nil
}

// webSettings validates the optional web UI section and applies defaults.
// The UI is enabled only when credentials are present, so an operator can
// never expose the panel with an empty password by accident. Extra accounts
// from web.users must bind to a trusted Telegram host for audit.
func webSettings(f *File, adminIDs []int64) (struct {
	enabled  bool
	login    string
	password Secret
	addr     string
	ttl      time.Duration
	users    []WebAccount
}, error) {
	w := f.Web
	if w.Login == "" && w.Password == "" && len(w.Users) == 0 {
		return struct {
			enabled  bool
			login    string
			password Secret
			addr     string
			ttl      time.Duration
			users    []WebAccount
		}{}, nil
	}
	if w.Login == "" || w.Password == "" {
		return struct {
			enabled  bool
			login    string
			password Secret
			addr     string
			ttl      time.Duration
			users    []WebAccount
		}{}, &Error{Code: "config.invalid", Field: "web.login/web.password",
			Hint: "web UI requires both login and password; remove the section to disable it"}
	}
	accounts := []WebAccount{{Login: w.Login, Password: w.Password, TelegramID: f.Telegram.AdminUserID}}
	logins := map[string]bool{w.Login: true}
	for _, u := range w.Users {
		if u.Login == "" || u.Password == "" {
			return struct {
				enabled  bool
				login    string
				password Secret
				addr     string
				ttl      time.Duration
				users    []WebAccount
			}{}, &Error{Code: "config.invalid", Field: "web.users", Hint: "every extra account needs login and password"}
		}
		if logins[u.Login] {
			return struct {
				enabled  bool
				login    string
				password Secret
				addr     string
				ttl      time.Duration
				users    []WebAccount
			}{}, &Error{Code: "config.invalid", Field: "web.users", Hint: "duplicate login"}
		}
		logins[u.Login] = true
		// Audit requires a real host: the binding must name a trusted
		// Telegram user from admin_user_id/admin_user_ids.
		if !slices.Contains(adminIDs, u.TelegramID) {
			return struct {
				enabled  bool
				login    string
				password Secret
				addr     string
				ttl      time.Duration
				users    []WebAccount
			}{}, &Error{Code: "config.invalid", Field: "web.users", Hint: "telegram_id must be one of telegram.admin_user_id / admin_user_ids"}
		}
		accounts = append(accounts, WebAccount{Login: u.Login, Password: u.Password, TelegramID: u.TelegramID})
	}
	addr := strings.TrimSpace(w.Addr)
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return struct {
			enabled  bool
			login    string
			password Secret
			addr     string
			ttl      time.Duration
			users    []WebAccount
		}{}, &Error{Code: "config.invalid", Field: "web.addr", Hint: "use host:port, e.g. 127.0.0.1:8080"}
	}
	ttl := w.SessionTTL.Std()
	if ttl == 0 {
		ttl = 12 * time.Hour
	}
	if ttl < time.Minute || ttl > 7*24*time.Hour {
		return struct {
			enabled  bool
			login    string
			password Secret
			addr     string
			ttl      time.Duration
			users    []WebAccount
		}{}, &Error{Code: "config.invalid", Field: "web.session_ttl", Hint: "between 1m and 7d"}
	}
	return struct {
		enabled  bool
		login    string
		password Secret
		addr     string
		ttl      time.Duration
		users    []WebAccount
	}{true, w.Login, w.Password, addr, ttl, accounts}, nil
}

// LLMSettings is the model configuration the engine needs.
type LLMSettings struct {
	BaseURL         string
	Model           string
	APIKey          Secret
	Timeout         time.Duration
	ReasoningEffort string
	CostInputPer1M  float64
	CostOutputPer1M float64
	StageDeadlines  map[string]time.Duration
}

// Engine is the settings of the engine process.
type Engine struct {
	LLM      LLMSettings
	LogLevel string
}

// ForEngine validates only engine settings. The game chat, admin id and database
// are irrelevant here.
func ForEngine(f *File) (Engine, error) {
	var c Engine
	if f.LLM.BaseURL == "" || f.LLM.Model == "" {
		return c, &Error{Code: "config.required", Field: "llm.base_url/llm.model"}
	}
	if f.LLM.Timeout.Std() <= 0 {
		return c, &Error{Code: "config.invalid", Field: "llm.timeout", Hint: "must be a positive duration"}
	}
	switch f.LLM.ReasoningEffort {
	case "low", "medium", "high":
	default:
		return c, &Error{Code: "config.invalid", Field: "llm.reasoning_effort", Hint: "use low, medium or high"}
	}
	if f.LLM.APIKey == "" {
		// The engine cannot run a paid provider without a key. Report the field,
		// never a guessed value.
		return c, &Error{Code: "config.required", Field: "llm.api_key", Hint: "put the provider key in config.yml or LLM_API_KEY"}
	}
	deadlines := make(map[string]time.Duration, len(f.LLM.StageDeadlines))
	for stage, d := range f.LLM.StageDeadlines {
		deadlines[stage] = d.Std()
	}
	c = Engine{
		LLM: LLMSettings{
			BaseURL: f.LLM.BaseURL, Model: f.LLM.Model, APIKey: f.LLM.APIKey,
			Timeout: f.LLM.Timeout.Std(), ReasoningEffort: f.LLM.ReasoningEffort,
			CostInputPer1M: f.LLM.CostInputPer1M, CostOutputPer1M: f.LLM.CostOutputPer1M,
			StageDeadlines: deadlines,
		},
		LogLevel: f.Logging.Level,
	}
	return c, nil
}

func validateSchedule(s Schedule) error {
	if len(s.Cycles) != 2 {
		return &Error{Code: "config.invalid", Field: "schedule.cycles", Hint: "exactly two HH:MM points are required"}
	}
	if s.Cycles[0] >= s.Cycles[1] {
		return &Error{Code: "config.invalid", Field: "schedule.cycles", Hint: "cycle times must be ordered"}
	}
	for _, v := range s.Cycles {
		h, m, err := parseClock(v)
		if err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return &Error{Code: "config.invalid", Field: "schedule.cycles", Hint: "use 24-hour HH:MM"}
		}
	}
	if s.Step.Std() <= 0 || s.Window.Std() <= 0 || s.TopicBufferTTL.Std() < 0 {
		return &Error{Code: "config.invalid", Field: "schedule", Hint: "step and window must be positive; topic_buffer_ttl non-negative"}
	}
	return nil
}

func parseClock(v string) (int, int, error) {
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, 0, err
	}
	return t.Hour(), t.Minute(), nil
}

func validateNPC(n NPC) error {
	seen := map[string]bool{}
	for _, code := range n.Countries {
		if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
			return &Error{Code: "config.invalid", Field: "npc.countries", Hint: "use two-letter country codes"}
		}
		if seen[code] {
			return &Error{Code: "config.invalid", Field: "npc.countries", Hint: "duplicate country " + code}
		}
		seen[code] = true
	}
	return nil
}

// DatabaseURL prefers an explicit DATABASE_URL and otherwise builds the DSN from
// the coordinated POSTGRES_* values. Every component is escaped as a URL part.
func DatabaseURL() (string, error) {
	if v := strings.TrimSpace(os.Getenv("DATABASE_URL")); v != "" {
		return v, nil
	}
	password := os.Getenv("POSTGRES_PASSWORD")
	if password == "" {
		return "", &Error{Code: "config.required", Field: "POSTGRES_PASSWORD", Hint: "the container entrypoint reads it from DB_PASSWORD_FILE"}
	}
	host := envOr("POSTGRES_HOST", "127.0.0.1")
	port := envOr("POSTGRES_PORT", "5432")
	user := envOr("POSTGRES_USER", "game")
	name := envOr("POSTGRES_DB", "game")
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, password),
		Host:   host + ":" + port,
		Path:   "/" + name,
	}
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// NATSCredentials returns the broker URL, user and password for one role.
func NATSCredentials(role string) (string, string, string) {
	prefix := "NATS_" + strings.ToUpper(role) + "_"
	return envOr("NATS_URL", "nats://nats:4222"),
		envOr(prefix+"USER", role),
		os.Getenv(prefix + "PASSWORD")
}

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

// ValidateScenario checks that the scenario file is readable before startup
// proceeds to polling or migrations. It returns a field-level code.
func ValidateScenario(path string) error {
	fh, err := os.Open(path)
	if err != nil {
		return &Error{Code: "config.unreadable", Field: "game.scenario_path", Hint: fmt.Sprintf("cannot read %s", path), err: err}
	}
	return fh.Close()
}

// String renders the bot token field as non-empty without revealing it.
func (g Game) String() string {
	return fmt.Sprintf("game{admin:%d bot:%d tz:%s}", g.Admin, g.BotID, g.TZ)
}
