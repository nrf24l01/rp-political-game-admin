package runtime

import (
	"math"
)

// Budget is owned by a single sequential stage, never by a shared provider.
type Budget struct {
	Limits
	prices             Pricing
	prompt, completion int
	cost               float64
}

func newBudget(l Limits, p Pricing) (*Budget, error) {
	for _, n := range []float64{p.MaxStageUSD, p.InputPerMillion, p.OutputPerMillion} {
		if !(n > 0 && n <= 1e6) {
			return nil, ErrInvalid
		}
	}
	return &Budget{Limits: l, prices: p}, nil
}

// Limit checks the next full prompt (including tool history) and reserves a
// completion cap. Reject rather than silently dropping part of the evidence.
func (b *Budget) Limit(inputEstimate int) (int, error) {
	if b == nil || inputEstimate <= 0 || inputEstimate > b.Input-b.prompt {
		return 0, ErrInvalid
	}
	remaining := (b.prices.MaxStageUSD-b.cost)*1e6 - float64(inputEstimate)*b.prices.InputPerMillion
	tokens := min(float64(b.Output-b.completion), math.Floor(remaining/b.prices.OutputPerMillion))
	if tokens < 1 {
		return 0, ErrInvalid
	}
	return int(tokens), nil
}

// Charge accounts for each generation before any tools or output are accepted.
// For endpoints without usage, count approximately three UTF-8 bytes per token.
func (b *Budget) Charge(input, output, inputEstimate, outputEstimate int, cost float64) error {
	if input == 0 {
		input = inputEstimate
	}
	if output == 0 {
		output = outputEstimate
	}
	if input < 0 || output < 0 || input > b.Input-b.prompt || output > b.Output-b.completion || cost < 0 {
		return ErrInvalid
	}
	if cost == 0 {
		cost = (float64(input)*b.prices.InputPerMillion + float64(output)*b.prices.OutputPerMillion) / 1e6
	}
	b.prompt += input
	b.completion += output
	b.cost += cost
	if !(b.cost <= b.prices.MaxStageUSD) {
		return ErrInvalid
	}
	return nil
}
