// Package config is the single place that resolves application settings.
//
// A YAML file is read once at startup, defaults and non-empty environment
// overrides are applied, values are normalized and validated, and each role
// receives only its own typed subset. No other package reads os.Getenv for
// application settings.
package config

import (
	"fmt"
	"log/slog"
	"strings"
)

// Secret is a configuration value that must never be printed.
// It renders as a fixed marker through String, GoString, MarshalJSON and slog.
type Secret string

const redacted = "redacted"

func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return redacted
}

func (s Secret) GoString() string { return s.String() }

func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + s.String() + `"`), nil }

func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Reveal returns the underlying value. Callers must pass it directly to the
// client that needs it and must never log the result.
func (s Secret) Reveal() string { return string(s) }

// Error is a safe, user-facing configuration failure. It never embeds a raw
// YAML fragment or a secret value.
type Error struct {
	Code  string // config.unreadable, config.too_large, config.syntax, config.required, config.invalid, config.deprecated
	Field string
	Line  int
	Hint  string
	err   error
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Code)
	if e.Field != "" {
		b.WriteString(": ")
		b.WriteString(e.Field)
	}
	if e.Line > 0 {
		fmt.Fprintf(&b, " (line %d)", e.Line)
	}
	if e.Hint != "" {
		b.WriteString(": ")
		b.WriteString(e.Hint)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.err }

// CodeOf returns the stable error code, if err is a configuration error.
func CodeOf(err error) string {
	for err != nil {
		if e, ok := err.(*Error); ok {
			return e.Code
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			break
		}
		err = u.Unwrap()
	}
	return "config.invalid"
}

// ExitCode maps a configuration failure to the documented process exit status:
// 2 for user settings, 1 otherwise.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	switch CodeOf(err) {
	case "config.unreadable", "config.too_large", "config.syntax",
		"config.required", "config.invalid", "config.deprecated":
		return 2
	}
	return 1
}
