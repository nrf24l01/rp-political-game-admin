// Package telegram renders Game's user-facing messages. Player text is always data.
package telegram

import (
	"bytes"
	"embed"
	"log/slog"
	"strings"
	"text/template"
)

//go:embed *.tmpl
var files embed.FS
var catalog = template.Must(template.New("messages").Option("missingkey=error").Funcs(template.FuncMap{
	"join": strings.Join,
	"list": func(items []string) string { return strings.Join(items, ", ") },
}).ParseFS(files, "*.tmpl"))

type Data map[string]any

func Text(name string, args ...any) string {
	var b bytes.Buffer
	var data any
	if len(args) > 0 {
		data = args[0]
	}
	if err := catalog.ExecuteTemplate(&b, name, data); err != nil {
		slog.Error("template_failed", "template", name)
		var fallback bytes.Buffer
		if catalog.ExecuteTemplate(&fallback, "unavailable", nil) != nil {
			return ""
		}
		return strings.TrimSpace(fallback.String())
	}
	return strings.TrimSpace(b.String())
}
