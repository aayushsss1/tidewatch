package main

// price is USD per million tokens. longIn and longOut apply to calls whose prompt exceeds
// 100K tokens; zero means the model has a single tier.
type price struct{ in, out, longIn, longOut float64 }

// prices is the small table used to estimate spend. Extend it when benchmarking a new model.
// Haiku is $0.10/$0.50 per MTok for prompts up to 100K tokens and $0.50/$2.50 above that.
var prices = map[string]price{
	"claude-haiku-5-5":  {0.10, 0.50, 0.50, 2.50},
	"claude-sonnet-5-5": {2, 10, 0, 0},
	"claude-opus-5-5":   {4, 20, 0, 0},
}

// Cached prompt tokens are priced relative to the input price of the tier in use: a cache
// read costs 0.1x and a cache write 1.25x (the 5-minute cache).
const (
	cacheReadFactor  = 0.1
	cacheWriteFactor = 1.25
)

// tokens is a set of token counts. In excludes cached tokens.
type tokens struct{ in, out, cacheRead, cacheWrite int }

// usd estimates the cost of the token counts under model; ok is false for an unknown model.
// long is the part of all that belongs to calls with a prompt over 100K tokens, charged at
// the model's long-prompt rate when it has one.
func usd(model string, all, long tokens) (cost float64, ok bool) {
	p, ok := prices[model]
	li, lo := p.longIn, p.longOut
	if li == 0 {
		li, lo = p.in, p.out
	}
	short := tokens{all.in - long.in, all.out - long.out, all.cacheRead - long.cacheRead, all.cacheWrite - long.cacheWrite}
	tier := func(t tokens, in, out float64) float64 {
		return float64(t.in)*in + float64(t.out)*out +
			float64(t.cacheRead)*in*cacheReadFactor + float64(t.cacheWrite)*in*cacheWriteFactor
	}
	return (tier(short, p.in, p.out) + tier(long, li, lo)) / 1e6, ok
}
