package claude

import (
	"log/slog"
	"strings"
)

// Price is USD per million tokens.
type Price struct {
	Input, Output, CacheWrite, CacheRead float64
}

// Prices per MTok (Anthropic first-party API, checked 2026-12-10 via the claude-api skill).
// Cache writes use the 5-minute TTL rate (1.25x input).
var prices = map[string]Price{
	"claude-opus-5-5":   {Input: 4.00, Output: 20.00, CacheWrite: 5.00, CacheRead: 0.20},
	"claude-sonnet-5-5": {Input: 2.00, Output: 10.00, CacheWrite: 2.50, CacheRead: 0.10},
	// Haiku 5.5: $0.10/$0.50 for prompts <= 100K tokens; cache read assumed 0.1x input.
	"claude-haiku-5-5": {Input: 0.10, Output: 0.50, CacheWrite: 0.125, CacheRead: 0.01},
}

// Haiku 5.5 long-prompt tier (> 100K prompt tokens): $0.50/$2.50.
var haikuLong = Price{Input: 0.50, Output: 2.50, CacheWrite: 0.625, CacheRead: 0.05}

const haikuLongThreshold = 100_000

// fallbackPrice is the most expensive known price, used for unknown models so the
// budget guard errs on the side of overcounting.
var fallbackPrice = func() Price {
	var p Price
	for _, v := range prices {
		if v.Input > p.Input {
			p = v
		}
	}
	return p
}()

// PriceFor returns the price for model (exact id, or a known id as prefix, e.g. dated
// snapshots) and whether the model was known.
func PriceFor(model string) (Price, bool) {
	if p, ok := prices[model]; ok {
		return p, true
	}
	for id, p := range prices {
		if strings.HasPrefix(model, id) {
			return p, true
		}
	}
	return fallbackPrice, false
}

// Cost returns the USD cost of one call. in = uncached input tokens (usage.input_tokens),
// cacheRead = cache_read_input_tokens, cacheWrite = cache_creation_input_tokens.
// Unknown models are priced at the most expensive known model (and logged).
func Cost(model string, in, out, cacheRead, cacheWrite int) float64 {
	p, ok := PriceFor(model)
	if !ok {
		slog.Warn("claude: unknown model, pricing at most expensive known model", "model", model)
	}
	if strings.HasPrefix(model, "claude-haiku-5-5") && in+cacheRead+cacheWrite > haikuLongThreshold {
		p = haikuLong
	}
	return (float64(in)*p.Input + float64(out)*p.Output +
		float64(cacheRead)*p.CacheRead + float64(cacheWrite)*p.CacheWrite) / 1e6
}
