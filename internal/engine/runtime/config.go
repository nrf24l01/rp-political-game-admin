package runtime

import (
	"errors"
	"time"
)

// Limits bound one complete stage: its tool calls, prompt and completion tokens
// and its deadline. The repair pass shares the same budget.
type Limits struct {
	Calls    int
	Input    int
	Output   int
	Deadline time.Duration
}

// Pricing sets per-million-token fallback rates and the USD cap of one stage.
// A provider-reported cost takes precedence over the rates.
type Pricing struct {
	InputPerMillion, OutputPerMillion, MaxStageUSD float64
}

// Config is an immutable snapshot of the stage limits of one process. The zero
// value selects the built-in limits, so a Service needs no extra wiring; a copy
// narrowed with WithDeadlines replaces the mutable package-level configuration
// of the earlier engine. No default is written back to package state.
type Config struct {
	Limits  map[string]Limits
	Pricing Pricing
}

// builtinLimits returns a fresh map, so callers can neither observe nor corrupt
// another Config.
func builtinLimits() map[string]Limits {
	return map[string]Limits{
		"extract":    {0, 10000, 8000, 45 * time.Second},
		"npc_plan":   {6, 14000, 6000, 60 * time.Second},
		"npc_select": {0, 4000, 800, 20 * time.Second},
		"npc_write":  {0, 5000, 3000, 35 * time.Second},
		"battle":     {10, 60000, 16000, 120 * time.Second},
		"answer":     {5, 10000, 3000, 45 * time.Second},
		"review":     {0, 14000, 8000, 50 * time.Second},
	}
}

// builtinPricing is the baseline estimate used when no tariff is configured.
func builtinPricing() Pricing {
	return Pricing{InputPerMillion: 0.15, OutputPerMillion: 0.60, MaxStageUSD: 0.10}
}

// DefaultConfig returns a Config with the built-in limits.
func DefaultConfig() Config { return Config{}.normalized() }

// WithDeadlines returns a copy with the configured stage deadlines replaced.
// The receiver and the input map are never modified, so a Config can be shared
// by concurrent stages.
func (c Config) WithDeadlines(deadlines map[string]time.Duration) (Config, error) {
	out := c.normalized()
	for stage, d := range deadlines {
		l, ok := out.Limits[stage]
		if !ok {
			return Config{}, errors.New("runtime: unknown stage in deadlines")
		}
		if d <= 0 {
			return Config{}, errors.New("runtime: deadline must be positive")
		}
		l.Deadline = d
		out.Limits[stage] = l
	}
	return out, nil
}

// normalized copies the defaults and overlays the configured stages. Unknown
// stage names are dropped here because Config exposes no way to add them: an
// operator typo is reported by WithDeadlines.
func (c Config) normalized() Config {
	limits := builtinLimits()
	for stage, l := range c.Limits {
		if _, ok := limits[stage]; ok {
			limits[stage] = l
		}
	}
	pricing := c.Pricing
	if pricing == (Pricing{}) {
		pricing = builtinPricing()
	}
	return Config{Limits: limits, Pricing: pricing}
}

// stage returns the limits of one stage and the active pricing.
func (c Config) stage(name string) (Limits, Pricing, error) {
	n := c.normalized()
	l, ok := n.Limits[name]
	if !ok {
		return Limits{}, Pricing{}, ErrInvalid
	}
	return l, n.Pricing, nil
}
