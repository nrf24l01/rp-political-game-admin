// Package domain contains deterministic rules shared by Game and Engine.
package domain

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	js "github.com/santhosh-tekuri/jsonschema/v6"
	"io"
	"strings"
	"unicode/utf8"
)

//go:embed schemas/*.json
var schemas embed.FS
var compiled = map[string]*js.Schema{}
var raw = map[string]json.RawMessage{}
var ErrInvalid = errors.New("schema_invalid")

func init() {
	files, err := schemas.ReadDir("schemas")
	if err != nil {
		panic(err)
	}
	for _, entry := range files {
		data, err := schemas.ReadFile("schemas/" + entry.Name())
		if err != nil {
			panic(err)
		}
		doc, err := js.UnmarshalJSON(bytes.NewReader(data))
		if err != nil {
			panic(err)
		}
		c := js.NewCompiler()
		if err = c.AddResource(entry.Name(), doc); err != nil {
			panic(err)
		}
		schema, err := c.Compile(entry.Name())
		if err != nil {
			panic(err)
		}
		name := strings.TrimSuffix(entry.Name(), ".json")
		compiled[name] = schema
		raw[name] = data
	}
}
func Schema(name string) json.RawMessage { return bytes.Clone(raw[name]) }

// Reject duplicate keys before decoding into a struct (encoding/json merges them).
func distinct(d *json.Decoder, depth int) bool {
	if depth > 20 {
		return false
	}
	token, err := d.Token()
	if err != nil {
		return false
	}
	if token == json.Delim('{') || token == json.Delim('[') {
		seen := map[string]bool{}
		for d.More() {
			if token == json.Delim('{') {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok || seen[key] {
					return false
				}
				seen[key] = true
			}
			if !distinct(d, depth+1) {
				return false
			}
		}
		_, err = d.Token()
	}
	return err == nil
}

// shape rejects duplicate object keys, trailing data and invalid UTF-8 before a
// document is decoded: encoding/json silently merges duplicate keys.
func shape(data []byte) error {
	if !utf8.Valid(data) {
		return ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if !distinct(dec, 0) {
		return ErrInvalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrInvalid
	}
	return nil
}
func Validate(name string, data []byte) error {
	s := compiled[name]
	if s == nil || len(data) > 900<<10 {
		return ErrInvalid
	}
	if shape(data) != nil {
		return ErrInvalid
	}
	obj, err := js.UnmarshalJSON(bytes.NewReader(data))
	if err != nil || s.Validate(obj) != nil {
		return ErrInvalid
	}
	return nil
}

type Source struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	Date    string `json:"date,omitempty"`
	Country string `json:"country,omitempty"`
	// Author is the Telegram user id of the author, when known.
	Author int64 `json:"author,omitempty"`
	// AuthorTag is the historical Telegram tag as known at the event moment
	// (Message.sender_tag of the post). It travels into the model context
	// with the message but never grants permissions on its own. It stays
	// empty when Telegram did not send one; the current getChatMember hint
	// never lands here.
	AuthorTag string `json:"author_tag,omitempty"`
	// CurrentTagHint is the actual current tag from getChatMember, attached
	// only when no historical sender_tag is stored. It is explicitly a
	// current value and must not be presented as history to the model.
	CurrentTagHint string `json:"current_tag_hint,omitempty"`
	// WarPost marks a message accepted into the war chronicle. Its text is a
	// public record of statements: a set/add extracted from it is a claim
	// about intentions, never an installed fact.
	WarPost bool `json:"war_post,omitempty"`
}
type Extraction struct {
	Effects    []Effect `json:"effects"`
	Unresolved []string `json:"unresolved"`
}
type Effect struct {
	Subject string  `json:"subject"`
	Key     string  `json:"key"`
	Op      string  `json:"op"`
	Value   string  `json:"value"`
	Quote   string  `json:"quote"`
	At      *string `json:"at"`
}
type Answer struct {
	Status string   `json:"status"`
	Text   string   `json:"text"`
	Refs   []string `json:"refs"`
}
type Allowed map[string]bool

func (a Allowed) Check(refs []string) bool {
	for _, ref := range refs {
		if !a[ref] {
			return false
		}
	}
	return true
}
func CheckAnswer(data []byte, allowed Allowed) (Answer, error) {
	var v Answer
	if Validate("answer", data) != nil || json.Unmarshal(data, &v) != nil || !allowed.Check(v.Refs) || len(v.Refs) == 0 && v.Status != "unknown" {
		return Answer{}, ErrInvalid
	}
	return v, nil
}

// NormalizeToolArgs fills omitted nullable fields. Models often omit null
// optional fields although the published tool schema lists the key.
func NormalizeToolArgs(name string, raw json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, ErrInvalid
	}
	switch name {
	case "search_events":
		if _, ok := obj["cursor"]; !ok {
			obj["cursor"] = json.RawMessage("null")
		}
	case "read_battles":
		if _, ok := obj["region"]; !ok {
			obj["region"] = json.RawMessage("null")
		}
	}
	return json.Marshal(obj)
}
