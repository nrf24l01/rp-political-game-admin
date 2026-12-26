package telegram

import (
	"strings"
	"testing"
)

func TestUntrustedText(t *testing.T) {
	if !strings.Contains(Text("failed", "{{.Secret}}"), "{{.Secret}}") {
		t.Fatal("template injection")
	}
}
