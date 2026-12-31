package domain

import (
	"encoding/json"
	"errors"
)

// Battle mirrors schemas/battle.json. Ranges are integer or both null.
type Battle struct {
	Outcome string       `json:"outcome"`
	Summary string       `json:"summary"`
	Sides   []BattleSide `json:"sides"`
	Damage  []Damage     `json:"damage"`
	Changes []Change     `json:"changes"`
	Caveats []string     `json:"caveats"`
	Refs    []string     `json:"refs"`
}
type BattleSide struct {
	Side         string   `json:"side"`
	Achieved     []string `json:"achieved"`
	Failed       []string `json:"failed"`
	Breakthrough []string `json:"breakthroughs"`
	Losses       []Loss   `json:"losses"`
	Refs         []string `json:"refs"`
}
type Loss struct {
	Pool     string   `json:"pool"`
	Category string   `json:"category"`
	Unit     string   `json:"unit"`
	Min      *int64   `json:"min"`
	Max      *int64   `json:"max"`
	Basis    string   `json:"basis"`
	Refs     []string `json:"refs"`
}
type Damage struct {
	Owner string   `json:"owner"`
	Asset string   `json:"asset"`
	State string   `json:"state"`
	Refs  []string `json:"refs"`
}
type Change struct {
	Region string   `json:"region"`
	Before string   `json:"before"`
	After  string   `json:"after"`
	Refs   []string `json:"refs"`
}

var ErrBattle = errors.New("invalid_battle")

// CheckBattle applies the rules that JSON Schema cannot express. The
// entities map carries host-created countries, so dynamic codes resolve the
// same way scenario seeds do; the optional countries catalog is the explicit
// set of host-created country codes (country_title), which may be longer
// than the two-letter seed shape.
func CheckBattle(data []byte, pools []Pool, allowed Allowed, assets map[string]string, control map[string]string, entities map[string][]string, countries ...map[string]bool) (Battle, error) {
	var b Battle
	if Validate("battle", data) != nil || json.Unmarshal(data, &b) != nil {
		return b, ErrBattle
	}
	if len(b.Sides) != 2 || b.Sides[0].Side == b.Sides[1].Side {
		return b, ErrBattle
	}
	byID := map[string]Pool{}
	for _, p := range pools {
		byID[p.ID] = p
	}
	totals := map[string]int64{}
	for _, side := range b.Sides {
		if !allowed.Check(side.Refs) {
			return b, ErrBattle
		}
		for _, l := range side.Losses {
			p, ok := byID[l.Pool]
			if !ok || p.Side != side.Side || p.Unit != l.Unit || !allowed.Check(l.Refs) {
				return b, ErrBattle
			}
			if (l.Min == nil) != (l.Max == nil) || l.Min != nil && (*l.Min < 0 || *l.Max < *l.Min) {
				return b, ErrBattle
			}
			if l.Max != nil {
				totals[p.ID] += *l.Max
				if p.Max != nil && totals[p.ID] > int64(*p.Max) {
					return b, ErrBattle
				}
			}
		}
		if len(side.Refs) == 0 {
			// A side without any refs stayed silent: it performed no
			// actions and must stay empty — no invented claims. The
			// outcome itself is free: the acting side may still win.
			if len(side.Losses) > 0 || len(side.Achieved) > 0 || len(side.Failed) > 0 || len(side.Breakthrough) > 0 {
				return b, ErrBattle
			}
		}
	}
	for _, d := range b.Damage {
		if !allowed.Check(d.Refs) || assets[d.Asset] == "" {
			return b, ErrBattle
		}
		if d.Owner != "A" && d.Owner != "B" {
			return b, ErrBattle
		}
		if assets[d.Asset] == "destroyed" {
			return b, ErrBattle
		}
	}
	var codes map[string]bool
	if len(countries) > 0 {
		codes = countries[0]
	}
	seen := map[string]bool{}
	for _, c := range b.Changes {
		if !allowed.Check(c.Refs) || seen[c.Region] || c.Before != control[c.Region] || c.Before == c.After || !isCountryValue(codes, c.After) {
			return b, ErrBattle
		}
		seen[c.Region] = true
	}
	if !allowed.Check(b.Refs) {
		return b, ErrBattle
	}
	return b, nil
}
