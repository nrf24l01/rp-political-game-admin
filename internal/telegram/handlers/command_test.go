package handlers

import "testing"

func TestParse(t *testing.T) {
	cases := []struct {
		in, token, args string
	}{
		{"/battle GB DE", "/battle", "GB DE"},
		{"/battle@my_bot GB DE", "/battle", "GB DE"},
		{"/secret DE GB до=1936-09-01 текст", "/secret", "DE GB до=1936-09-01 текст"},
		{"обычный вопрос", "", "обычный вопрос"},
		{"/start", "/start", ""},
	}
	for _, c := range cases {
		got := Parse(c.in)
		if got.Token != c.token || got.Args != c.args {
			t.Errorf("Parse(%q)=%+v want %q %q", c.in, got, c.token, c.args)
		}
	}
}

func TestCommandNameNeverEchoesSecrets(t *testing.T) {
	if got := CommandName("ТЕСТ_СЕКРЕТ_МЕТКА"); got != "private_text" {
		t.Fatalf("free text: %s", got)
	}
	if got := CommandName("/nonsense secret"); got != "unknown_command" {
		t.Fatalf("unknown command: %s", got)
	}
	if got := CommandName("/ask@bot q"); got != "/ask" {
		t.Fatalf("known command: %s", got)
	}
}

func TestStripBotSuffixKeepsArguments(t *testing.T) {
	if got := StripBotSuffix("/battle@bot"); got != "/battle" {
		t.Fatal(got)
	}
	if got := StripBotSuffix("/start"); got != "/start" {
		t.Fatal(got)
	}
}
