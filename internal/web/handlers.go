package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DTOs shared by the HTTP layer and the frontend.

// ImportUpload is an uploaded result.json with optional manual boundaries
// (an id or t.me link), a source topic named by a link to any of its
// messages, and hand-selected message ids for unreliable topics.
type ImportUpload struct {
	Name       string
	Data       []byte
	Boundaries string
	Topic      string
	Selected   []int64
}

// EventFilter is the overview query: country, free text search and date
// bounds. All filtering happens in SQL over stored revisions; no model call.
type EventFilter struct {
	// Countries is a multi-select: posts whose author country or affected
	// countries match any of the codes. Empty means no filter.
	Countries []string `json:"countries"`
	// Country is the deprecated single-code form.
	Country string `json:"country"`
	Query   string `json:"query"`
	From    string `json:"from"`
	To      string `json:"to"`
	Limit   int    `json:"limit"`
	// MsgID jumps to one event: the deep-link filter from the AI journal.
	MsgID int64 `json:"msg_id"`
}

// AddEventRequest is a manual host correction: an event with a source. It may
// affect several countries at once.
type AddEventRequest struct {
	Countries []string `json:"countries"`
	// Country is the deprecated single-country form; it merges into Countries.
	Country string `json:"country"`
	Day     string `json:"day"`
	Text    string `json:"text"`
	Source  string `json:"source"`
}

// SetTagRequest binds a Telegram tag to a country/player manually.
type SetTagRequest struct {
	Tag     string `json:"tag"`
	Country string `json:"country"`
	Player  int64  `json:"player"`
}

// SandboxBattleRequest carries hand-entered briefs; nothing here is read from
// Telegram or written back to game storage.
type SandboxBattleRequest struct {
	PartyA string `json:"party_a"`
	PartyB string `json:"party_b"`
	BriefA string `json:"brief_a"`
	BriefB string `json:"brief_b"`
	// UseCurrentDay pulls only the two parties' public context from the
	// current snapshot; without it the battle runs on the briefs alone.
	UseCurrentDay bool `json:"use_current_day"`
}

// SandboxBattleResult is the private answer shown only to the host.
type SandboxBattleResult struct {
	Result json.RawMessage `json:"result"`
	Cost   *float64        `json:"cost"`
	Error  string          `json:"error,omitempty"`
}

// account matches the credentials against every configured account: the
// primary login/password plus web.users. The TelegramID binding is returned
// for audit attribution.
func (s *Server) account(login, password string) (int64, bool) {
	if subtleCompare(login, s.opt.Cfg.WebLogin) && subtleCompare(password, string(s.opt.Cfg.WebPassword)) {
		return s.opt.Cfg.Admin, true
	}
	for _, a := range s.opt.Cfg.WebUsers {
		if subtleCompare(login, a.Login) && subtleCompare(password, string(a.Password)) {
			return a.TelegramID, true
		}
	}
	return 0, false
}

// login authenticates the host against config credentials. Failures are
// rate-limited per address; responses are identical for wrong login and
// wrong password.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	key := remoteKey(r)
	if s.lim.locked(key) {
		s.fail(w, http.StatusTooManyRequests, "слишком много попыток, повторите позже")
		return
	}
	var req struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	lim := &ioLimited{r: r, left: 4096}
	if json.NewDecoder(lim).Decode(&req) != nil {
		s.fail(w, http.StatusBadRequest, "неверный запрос")
		return
	}
	if _, ok := s.account(req.Login, req.Password); !ok {
		s.lim.fail(key)
		s.fail(w, http.StatusUnauthorized, "неверный логин или пароль")
		return
	}
	s.lim.reset(key)
	// The signing key derives from the credentials just verified: the token
	// survives restarts for as long as the password stands.
	csrf, err := randomID()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, "внутренняя ошибка")
		return
	}
	if err := s.issue(w, r, req.Login, req.Password, csrf); err != nil {
		s.fail(w, http.StatusInternalServerError, "внутренняя ошибка")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"login": req.Login, "csrf": csrf})
}

// subtleCompare is constant-time equality that tolerates unequal lengths
// without short-circuiting early on content.
func subtleCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func remoteKey(r *http.Request) string {
	host, _, err := splitHost(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func splitHost(addr string) (string, string, error) {
	i := len(addr) - 1
	for ; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i], addr[i+1:], nil
		}
	}
	return addr, "", nil
}

// logout clears the cookie and drops the token id into the denylist until
// its own expiry, so the remembered cookie is not enough to come back.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if claims, _, _, ok := s.verify(c.Value); ok {
			if !csrfOK(r, &session{CSRF: claims.CSRF}) {
				s.fail(w, http.StatusForbidden, "csrf")
				return
			}
			s.deny.add(claims.JTI, time.Unix(claims.Expires, 0))
		}
	}
	clearSessionCookie(w)
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// me tells the shell who is logged in; the frontend redirects guests.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.writeJSON(w, http.StatusOK, map[string]any{"login": ""})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"login": sess.Login, "csrf": sess.CSRF})
}

// accountByLogin re-resolves one configured account by its login only: the
// Telegram binding of the audit comes from here, and a login removed from the
// config loses its tokens even before they expire.
func (s *Server) accountByLogin(login string) (string, int64, bool) {
	for _, a := range s.accounts() {
		if a.Login == login {
			return string(a.Password), a.TelegramID, true
		}
	}
	return "", 0, false
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	msgID, _ := strconv.ParseInt(q.Get("msg_id"), 10, 64)
	out, err := s.opt.Provider.Events(r.Context(), EventFilter{
		Country: q.Get("country"), Query: q.Get("query"),
		From: q.Get("from"), To: q.Get("to"), Limit: limit, MsgID: msgID,
	})
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// warDetail serves the read-only detail of one conflict topic.
func (s *Server) warDetail(w http.ResponseWriter, r *http.Request) {
	thread, err := strconv.ParseInt(r.PathValue("thread"), 10, 64)
	if err != nil || thread == 0 {
		s.fail(w, http.StatusBadRequest, "неверный топик")
		return
	}
	out, err := s.opt.Provider.War(r.Context(), thread)
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// warCalculate starts one calculation of the conflict on behalf of the
// session host: session, CSRF and the initiator ride in the context, same
// as every other mutation.
func (s *Server) warCalculate(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	thread, err := strconv.ParseInt(r.PathValue("thread"), 10, 64)
	if err != nil || thread == 0 {
		s.fail(w, http.StatusBadRequest, "неверный топик")
		return
	}
	out, err := s.opt.Provider.WarCalculate(withHost(r, sess).Context(), thread)
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// parseStatus serves post parse statuses for the overview.
func (s *Server) parseStatus(w http.ResponseWriter, r *http.Request) {
	out, err := s.opt.Provider.ParseStatus(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// knowledge serves the snapshot knowledge view: facts and their sources with
// real per-country visibility, no model calls.
func (s *Server) knowledge(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out, err := s.opt.Provider.Knowledge(r.Context(), q.Get("country"), q.Get("query"), q.Get("day"))
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// fetchTagHints pulls current tags from getChatMember for authors whose
// historical sender_tag is unknown. Result is a display hint, never history.
func (s *Server) fetchTagHints(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	var req struct {
		Authors []int64 `json:"authors"`
	}
	if r.ContentLength > 0 {
		lim := &ioLimited{r: r, left: 1 << 20}
		if json.NewDecoder(lim).Decode(&req) != nil {
			s.fail(w, http.StatusBadRequest, "неверный JSON")
			return
		}
	}
	out, err := s.opt.Provider.FetchTagHints(r.Context(), req.Authors)
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) country(fn func(w http.ResponseWriter, r *http.Request, code string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.current(w, r)
		if !ok {
			s.fail(w, http.StatusUnauthorized, "требуется вход")
			return
		}
		if !csrfOK(r, sess) {
			s.fail(w, http.StatusForbidden, "csrf")
			return
		}
		// The provider sees the real acting host, same as generic mutations.
		fn(w, withHostReq(r, sess), r.PathValue("code"))
	}
}

// withHost injects the session's Telegram host into the request context.
func withHost(r *http.Request, sess *session) *http.Request {
	return r.WithContext(withHostCtx(r.Context(), sess.TelegramID))
}

func (s *Server) assignCountry(w http.ResponseWriter, r *http.Request, code string) {
	var req struct {
		Player int64 `json:"player"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		s.fail(w, http.StatusBadRequest, "неверный JSON")
		return
	}
	if err := s.opt.Provider.AssignCountry(r.Context(), code, req.Player); err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) countryActive(w http.ResponseWriter, r *http.Request, code string) {
	var req struct {
		Active bool `json:"active"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		s.fail(w, http.StatusBadRequest, "неверный JSON")
		return
	}
	if err := s.opt.Provider.SetCountryActive(r.Context(), code, req.Active); err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) npcEnabled(w http.ResponseWriter, r *http.Request, code string) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		s.fail(w, http.StatusBadRequest, "неверный JSON")
		return
	}
	if err := s.opt.Provider.SetNPC(r.Context(), code, req.Enabled); err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) setTag(ctx context.Context, req SetTagRequest) (any, error) {
	if req.Tag == "" {
		return nil, errUser("укажите тег")
	}
	if err := s.opt.Provider.SetTag(ctx, req.Tag, req.Country, req.Player, "manual"); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

func (s *Server) sandbox(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	var req SandboxBattleRequest
	lim := &ioLimited{r: r, left: 1 << 20}
	if json.NewDecoder(lim).Decode(&req) != nil {
		s.fail(w, http.StatusBadRequest, "неверный JSON")
		return
	}
	s.Hub.Publish("sandbox_started", map[string]string{"party_a": req.PartyA, "party_b": req.PartyB})
	out, err := s.opt.Provider.SandboxBattle(r.Context(), req)
	if err != nil {
		s.Hub.Publish("sandbox_error", map[string]string{"error": safeMessage(err)})
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.Hub.Publish("sandbox_done", map[string]bool{"ok": out.Error == ""})
	s.writeJSON(w, http.StatusOK, out)
}

// stream serves the progress feed over Server-Sent Events.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		s.fail(w, http.StatusInternalServerError, "sse_unsupported")
		return
	}
	id, ch := s.Hub.Subscribe()
	defer s.Hub.Unsubscribe(id)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
streamLoop:
	for {
		select {
		case <-r.Context().Done():
			break streamLoop
		case ev := <-ch:
			raw, err := json.Marshal(ev)
			if err != nil {
				return
			}
			_, _ = w.Write(append([]byte("data: "), append(raw, '\n', '\n')...))
			fl.Flush()
		case <-keep.C:
			_, _ = w.Write([]byte(": keepalive\n\n"))
			fl.Flush()
		}
	}
}

func (s *Server) importUpload(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.fail(w, http.StatusBadRequest, "файл слишком большой или повреждён")
		return
	}
	file, head, err := r.FormFile("file")
	if err != nil {
		s.fail(w, http.StatusBadRequest, "прикрепите result.json")
		return
	}
	defer func() { _ = file.Close() }()
	buf := make([]byte, 0, head.Size)
	chunk := make([]byte, 64<<10)
	for {
		n, rerr := file.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if rerr != nil || int64(len(buf)) > 16<<20 {
			break
		}
	}
	out, err := s.opt.Provider.ImportPreviewOptions(r.Context(), ImportUpload{
		Name: head.Filename, Data: buf,
		Boundaries: r.FormValue("boundaries"),
		Topic:      r.FormValue("topic"),
		Selected:   parseIDList(r.FormValue("selected")),
	})
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) importStart(w http.ResponseWriter, r *http.Request) {
	s.providerVoid(w, r, s.opt.Provider.ImportStart)
}
func (s *Server) importPause(w http.ResponseWriter, r *http.Request) {
	s.providerVoid(w, r, s.opt.Provider.ImportPause)
}
func (s *Server) importResume(w http.ResponseWriter, r *http.Request) {
	s.providerVoid(w, r, s.opt.Provider.ImportResume)
}

func (s *Server) providerVoid(w http.ResponseWriter, r *http.Request, fn func(context.Context) error) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	if err := fn(r.Context()); err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// errUser is a plain provider error whose text is safe to show.
type errUser string

func (e errUser) Error() string { return string(e) }

// parseIDList reads a comma-separated id list from a form field.
func parseIDList(s string) []int64 {
	if s == "" {
		return nil
	}
	var out []int64
	for _, part := range strings.Split(s, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// LLMCallFilter is the journal list query.
type LLMCallFilter struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Stage   string `json:"stage"`
	Task    string `json:"task"`
	Status  string `json:"status"`
	TraceID string `json:"trace_id"`
	Limit   int    `json:"limit"`
	Offset  int    `json:"offset"`
}

// UnknownTagRequest asks the model to recognize a country behind a tag that
// the dictionary and the catalog do not know. The proposal is advisory: it
// never grants rights and never binds anything by itself.
type UnknownTagRequest struct {
	Tag    string   `json:"tag"`
	Author int64    `json:"author"`
	Texts  []string `json:"texts"`
}

func (s *Server) resolveUnknownTag(ctx context.Context, req UnknownTagRequest) (any, error) {
	return s.opt.Provider.ResolveUnknownTag(ctx, req)
}

// NPCListRequest carries a multi-line NPC country list.
type NPCListRequest struct {
	List string `json:"list"`
}

func (s *Server) setNPCList(ctx context.Context, req NPCListRequest) (any, error) {
	return s.opt.Provider.SetNPCList(ctx, req.List)
}

// CountryTitleRequest is a new or renamed country entry.
type CountryTitleRequest struct {
	Title string `json:"title"`
}

func (s *Server) addCountryTitle(ctx context.Context, req CountryTitleRequest) (any, error) {
	return s.opt.Provider.AddCountryTitle(ctx, req.Title)
}

func (s *Server) renameCountryTitle(w http.ResponseWriter, r *http.Request, code string) {
	var req CountryTitleRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		s.fail(w, http.StatusBadRequest, "неверный JSON")
		return
	}
	if err := s.opt.Provider.RenameCountryTitle(r.Context(), code, req.Title); err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) releaseCountry(w http.ResponseWriter, r *http.Request, code string) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	r = withHostReq(r, sess)
	out, err := s.opt.Provider.ReleaseCountry(r.Context(), code)
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteCountryTitle(w http.ResponseWriter, r *http.Request, code string) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	if err := s.opt.Provider.DeleteCountryTitle(r.Context(), code); err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// KnowledgeFilter narrows the extract-result list on the Знания ИИ screen.
type KnowledgeFilter struct {
	Country    string `json:"country"`
	Key        string `json:"key"`
	From       string `json:"from"`
	To         string `json:"to"`
	Query      string `json:"query"`
	Unresolved bool   `json:"unresolved"`
	Limit      int    `json:"limit"`
	Offset     int    `json:"offset"`
}

// KnowledgeChange names one effect inside one extract. Version is the
// optimistic token: the current game generation as seen by the host. Any
// rebuild or correction bumps it, so a change against a stale version is
// rejected instead of overwriting newer data. Generation is the effect-set
// generation the host saw.
type KnowledgeChange struct {
	MsgID      int64  `json:"msg_id"`
	Rev        int64  `json:"rev"`
	Generation int64  `json:"generation"`
	Version    int64  `json:"version"`
	Subject    string `json:"subject"`
	Key        string `json:"key"`
	Op         string `json:"op"`
	// Value is the corrected value; empty on delete.
	Value string `json:"value"`
	// Quote pins the exact effect when one revision holds several with the
	// same subject and key.
	Quote string `json:"quote"`
	// NewQuote optionally replaces the verbatim quote of the fixed effect;
	// it must remain an exact substring of the untouched source post.
	NewQuote string `json:"new_quote"`
	// Index is the optional zero-based position of the effect in the stored
	// effects array. Duplicated extracts (same subject, key, op and quote)
	// are indistinguishable by name alone: without Index such ambiguity is
	// rejected, with Index exactly the pointed effect is changed (it must
	// still name the same subject and key).
	Index *int `json:"index"`
}

// knowledgeEffects serves the extract results for the Знания ИИ screen.
func (s *Server) knowledgeEffects(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	r = withHostReq(r, sess)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	out, err := s.opt.Provider.KnowledgeEffects(r.Context(), KnowledgeFilter{
		Country: q.Get("country"), Key: q.Get("key"), From: q.Get("from"),
		To: q.Get("to"), Query: q.Get("query"), Unresolved: q.Get("unresolved") == "1",
		Limit: limit, Offset: offset,
	})
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// knowledgeFix applies a host-corrected value; knowledgeDeleteFact removes
// one erroneous effect. Both keep the source post and the full history.
func (s *Server) knowledgeChange(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.current(w, r)
		if !ok {
			s.fail(w, http.StatusUnauthorized, "требуется вход")
			return
		}
		if !csrfOK(r, sess) {
			s.fail(w, http.StatusForbidden, "csrf")
			return
		}
		var req KnowledgeChange
		if r.Body != nil {
			lim := &ioLimited{r: r, left: 1 << 20}
			if json.NewDecoder(lim).Decode(&req) != nil {
				s.fail(w, http.StatusBadRequest, "неверный JSON")
				return
			}
		}
		r = withHostReq(r, sess)
		var err error
		if kind == "fix" {
			_, err = s.opt.Provider.KnowledgeFix(r.Context(), req)
		} else {
			_, err = s.opt.Provider.KnowledgeDeleteFact(r.Context(), req)
		}
		if err != nil {
			s.fail(w, http.StatusBadRequest, safeMessage(err))
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// knowledgeReextract re-queues the completely unsolved extracts of one
// country after a model fix: session, CSRF and the optimistic version
// protect an explicit host action that starts a new generation.
func (s *Server) knowledgeReextract(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	if !csrfOK(r, sess) {
		s.fail(w, http.StatusForbidden, "csrf")
		return
	}
	var req KnowledgeReextractRequest
	if r.Body != nil {
		lim := &ioLimited{r: r, left: 1 << 20}
		if json.NewDecoder(lim).Decode(&req) != nil {
			s.fail(w, http.StatusBadRequest, "неверный JSON")
			return
		}
	}
	r = withHostReq(r, sess)
	out, err := s.opt.Provider.KnowledgeReextract(r.Context(), req)
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// llmCalls serves the journal list. Only authorized hosts: bodies may contain
// private game material.
func (s *Server) llmCalls(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	r = withHostReq(r, sess)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	out, err := s.opt.Provider.LLMCalls(r.Context(), LLMCallFilter{
		From: q.Get("from"), To: q.Get("to"), Stage: q.Get("stage"),
		Task: q.Get("task"), Status: q.Get("status"), TraceID: q.Get("trace_id"),
		Limit: limit, Offset: offset,
	})
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// llmCall serves one full record; the view is audited by the provider.
func (s *Server) llmCall(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.current(w, r)
	if !ok {
		s.fail(w, http.StatusUnauthorized, "требуется вход")
		return
	}
	r = withHostReq(r, sess)
	out, err := s.opt.Provider.LLMCall(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, http.StatusBadRequest, safeMessage(err))
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}
