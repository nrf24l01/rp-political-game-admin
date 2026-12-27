package telegram

import (
	"encoding/json"
	"testing"
)

// The historical tag must be decoded from the raw Telegram update
// (Message.sender_tag) and never guessed from username/custom_title.
func TestRawUpdateSenderTag(t *testing.T) {
	raw := `{"update_id":7,"message":{
		"message_id":501,"date":1735732860,
		"chat":{"id":-100123,"type":"supergroup","title":"Игра"},
		"from":{"id":111,"is_bot":false,"username":"current_nick","first_name":"Аня"},
		"sender_tag":"@исторический_тег",
		"text":"Германия объявляет мобилизацию"}}`
	up, err := newClientForTest().convert(decodeUpdate(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	if up.Tag != "@исторический_тег" {
		t.Fatalf("historical tag wrong: %q", up.Tag)
	}
	// No sender_tag in the update: the tag stays empty even though the User
	// object carries a username.
	raw2 := `{"update_id":8,"message":{
		"message_id":502,"date":1735732860,
		"chat":{"id":-100123,"type":"supergroup"},
		"from":{"id":222,"username":"someone"},
		"text":"ответ"}}`
	up2, err := newClientForTest().convert(decodeUpdate(t, raw2))
	if err != nil {
		t.Fatal(err)
	}
	if up2.Tag != "" {
		t.Fatalf("current username leaked as historical tag: %q", up2.Tag)
	}
}

// decodeUpdate parses one raw Telegram update JSON the same way the poller
// does, without a transport.
func decodeUpdate(t *testing.T, raw string) apiUpdate {
	t.Helper()
	var batch []apiUpdate
	body := `[` + raw + `]`
	if err := json.Unmarshal([]byte(body), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 {
		t.Fatalf("decode failed: %d", len(batch))
	}
	return batch[0]
}

func newClientForTest() *Client {
	return New("https://api.telegram.org", "1:test")
}
