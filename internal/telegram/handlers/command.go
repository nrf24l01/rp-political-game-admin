// Package handlers parses Telegram commands into a normalized form. It performs
// no database access and builds no replies; authorization is repeated by the
// operation that changes state.
package handlers

import "strings"

// Command is a parsed /command token. Args preserves the original user text
// after the token, including any bot suffix removal.
type Command struct {
	Token string // exact command without the @bot suffix, or "" for free text
	Args  string
}

// Known is the allowlist of supported command tokens.
var Known = map[string]bool{
	"/assistant": true, "/reg": true, "/start": true, "/menu": true, "/help": true,
	"/ask": true, "/secret": true, "/note": true, "/void": true, "/correct": true,
	"/import_preview": true, "/import_commit": true, "/date": true, "/assign": true,
	"/pause": true, "/resume": true, "/schedule_on": true, "/status": true,
	"/battle": true, "/a": true, "/b": true, "/check": true, "/resolve": true,
	"/round": true, "/close": true, "/reconcile": true, "/bind_events": true,
}

// FirstToken returns the first whitespace-delimited token.
func FirstToken(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// StripBotSuffix removes a trailing @bot_name from a command token. User
// arguments are never touched.
func StripBotSuffix(token string) string {
	if i := strings.Index(token, "@"); i >= 0 {
		return token[:i]
	}
	return token
}

// Parse splits text into a command token and the untouched remainder. A
// non-command text yields an empty Token and the whole text as Args.
func Parse(text string) Command {
	trimmed := strings.TrimSpace(text)
	token := FirstToken(trimmed)
	if !strings.HasPrefix(token, "/") {
		return Command{Args: trimmed}
	}
	args := strings.TrimSpace(strings.TrimPrefix(trimmed, token))
	return Command{Token: StripBotSuffix(token), Args: args}
}

// CommandName maps free text to a bounded audit vocabulary. The first word of a
// private message may be a secret, so unknown tokens are never echoed.
func CommandName(text string) string {
	token := FirstToken(strings.TrimSpace(text))
	if token == "" {
		return "private_text"
	}
	token = StripBotSuffix(token)
	if Known[token] {
		return token
	}
	if strings.HasPrefix(token, "/") {
		return "unknown_command"
	}
	return "private_text"
}
