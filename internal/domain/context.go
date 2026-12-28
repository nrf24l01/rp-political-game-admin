package domain

// Context is the public read model. It contains neither Telegram addresses nor authorization.
type Context struct {
	Version  string              `json:"scenario"`
	Date     string              `json:"date"`
	State    []Fact              `json:"state"`
	Evidence []Source            `json:"evidence"`
	Entities map[string][]string `json:"entities,omitempty"`
	// Countries lists the host-created country codes of the catalog
	// (country_title). Validation metadata: it rides with the job input so
	// the workflows can pass the explicit set back to the domain.
	Countries []string `json:"countries,omitempty"`
	Keys      []string `json:"keys,omitempty"`
	Places    []Place  `json:"map,omitempty"`
}
type Input struct {
	Context
	Source   *Source  `json:"source,omitempty"`
	Question string   `json:"question,omitempty"`
	Country  string   `json:"country,omitempty"`
	Profile  string   `json:"profile,omitempty"`
	Title    string   `json:"title,omitempty"`
	Recent   []Action `json:"recent,omitempty"`
	Round    *Round   `json:"round,omitempty"`
}
type Round struct {
	A         []Source `json:"A"`
	B         []Source `json:"B"`
	Unknown   []Source `json:"unknown,omitempty"`
	Overrides []Source `json:"overrides,omitempty"`
	Pools     []Pool   `json:"pools"`
	PartyA    string   `json:"party_a"`
	PartyB    string   `json:"party_b"`
}
type Pool struct {
	ID   string `json:"id"`
	Side string `json:"side"`
	Unit string `json:"unit"`
	Max  *int   `json:"max"`
}
type Action struct {
	Thread string `json:"thread"`
	Action string `json:"action"`
	Text   string `json:"text"`
}

func (c Context) Allowed() Allowed {
	a := Allowed{}
	for _, s := range c.Evidence {
		a[s.ID] = true
	}
	for _, f := range c.State {
		if f.Ref != "" {
			a[f.Ref] = true
		}
	}
	for _, p := range c.Places {
		a[p.ID] = true
	}
	return a
}

type Page struct {
	Sources []Source `json:"sources,omitempty"`
	State   []Fact   `json:"state,omitempty"`
	Places  []Place  `json:"places,omitempty"`
	Next    *string  `json:"next"`
}

func (p Page) Allowed() Allowed {
	return Context{Evidence: p.Sources, State: p.State, Places: p.Places}.Allowed()
}
