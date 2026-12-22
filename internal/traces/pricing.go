package traces

import (
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// Values of SpanRecord.CostSource.
const (
	costReported  = "reported"
	costEstimated = "estimated"
)

// rates are US dollars per million tokens. Zero means no published price.
type rates struct {
	input, output, cacheRead float64
	cacheWrite               float64 // short cache lifetime, or the only one
	cacheWriteLong           float64 // long cache lifetime
}

// modelPrice is one published price. A later from date replaces an earlier one.
type modelPrice struct {
	model string
	from  string // first UTC day it applies; empty means as published when checked
	rates
	// A request whose whole prompt is over longOver tokens uses long for every token.
	longOver int64
	long     rates
}

// Standard online list prices, checked on 2026-12-21:
//
//	OpenAI     https://developers.openai.com/api/docs/pricing
//	Google     https://ai.google.dev/gemini-api/docs/pricing
//	Anthropic  https://platform.claude.com/docs/en/about-claude/pricing
//
// Batch, priority, regional and subscription prices are not covered.
var modelPrices = []modelPrice{
	{model: "gpt-6.3-astra", rates: rates{8, 40, 0.40, 10, 20}, longOver: 272_000, long: rates{16, 60, 0.80, 20, 40}},
	{model: "gpt-6.2-astra", rates: rates{8, 40, 0.40, 10, 20}, longOver: 272_000, long: rates{16, 60, 0.80, 20, 40}},
	{model: "gpt-6.2-sol", rates: rates{2, 10, 0.10, 2.50, 5}, longOver: 272_000, long: rates{4, 15, 0.20, 5, 10}},
	{model: "gpt-6.1-sol", rates: rates{2, 10, 0.10, 2.50, 5}, longOver: 272_000, long: rates{4, 15, 0.20, 5, 10}},
	{model: "gpt-6.1-terra", rates: rates{1, 5, 0.05, 1.25, 2.50}, longOver: 272_000, long: rates{2, 7.50, 0.10, 2.50, 5}},
	{model: "gpt-6-luna", rates: rates{0.10, 0.50, 0.01, 0.125, 0.25}, longOver: 272_000, long: rates{0.20, 0.75, 0.02, 0.25, 0.50}},

	{model: "gemini-4-carbon", rates: rates{input: 4, output: 20, cacheRead: 0.20}},
	{model: "gemini-4-carbon", from: "2027-01-12", rates: rates{input: 4, output: 20, cacheRead: 0.20, cacheWrite: 5}},
	{model: "gemini-4-neon", rates: rates{input: 3, output: 15, cacheRead: 0.15}},
	{model: "gemini-4-neon", from: "2027-01-12", rates: rates{input: 3, output: 15, cacheRead: 0.15, cacheWrite: 3.75}},
	{model: "gemini-4-hydrogen", rates: rates{input: 1.50, output: 7.50, cacheRead: 0.075}},
	{model: "gemini-4-hydrogen", from: "2027-01-12", rates: rates{input: 1.50, output: 7.50, cacheRead: 0.075, cacheWrite: 1.875}},
	{model: "gemini-helium", rates: rates{input: 1.50, output: 7.50, cacheRead: 0.075}},

	{model: "claude-fable-5-2", rates: rates{8, 40, 0.20, 10, 16}},
	{model: "claude-fable-5-1", rates: rates{10, 50, 0.25, 12.50, 20}},
	{model: "claude-fable-5", rates: rates{10, 50, 1, 12.50, 20}},
	{model: "claude-opus-5-6", rates: rates{4, 20, 0.20, 5, 8}},
	{model: "claude-opus-5-5", rates: rates{4, 20, 0.20, 5, 8}},
	{model: "claude-opus-5", rates: rates{5, 25, 0.50, 6.25, 10}},
	{model: "claude-sonnet-5-6", rates: rates{2, 10, 0.10, 2.50, 4}},
	{model: "claude-sonnet-5-5", rates: rates{2, 10, 0.10, 2.50, 4}},
	{model: "claude-sonnet-5", rates: rates{2, 10, 0.20, 2.50, 4}},
	{model: "claude-sonnet-4-6", rates: rates{3, 15, 0.30, 3.75, 6}},
	{model: "claude-haiku-5-5", rates: rates{0.10, 0.50, 0.01, 0.125, 0.20}, longOver: 100_000, long: rates{0.50, 2.50, 0.05, 0.625, 1}},
	{model: "claude-haiku-4-5", rates: rates{1, 5, 0.10, 1.25, 2}},
}

var pricesByModel = func() map[string][]modelPrice {
	m := make(map[string][]modelPrice, len(modelPrices))
	for _, p := range modelPrices {
		m[p.model] = append(m[p.model], p)
	}
	return m
}()

// setCostSource marks a reported cost, or estimates a missing one. It must run
// before payloads are clipped or encrypted, because it reads the attributes.
func setCostSource(sp *SpanRecord) {
	if sp.CostUSD > 0 || sp.CostSource == costReported {
		if sp.CostSource != costEstimated {
			sp.CostSource = costReported
		}
		return
	}
	sp.CostSource = ""
	if cost, ok := estimateCost(sp); ok {
		sp.CostUSD, sp.CostSource = cost, costEstimated
	}
}

// estimateCost prices one request. It returns false when the model, or anything
// that changes its price, is not known for certain.
func estimateCost(sp *SpanRecord) (float64, bool) {
	if sp.Model == "" || sp.InputTokens < 0 || sp.OutputTokens < 0 || sp.CacheReadTokens < 0 || sp.CacheCreateTokens < 0 ||
		sp.InputTokens+sp.OutputTokens+sp.CacheReadTokens+sp.CacheCreateTokens == 0 {
		return 0, false
	}
	price, ok := findPrice(sp.Client, sp.Model, sp.StartNs)
	if !ok {
		return 0, false
	}
	attrs, ok := readPriceAttrs(sp.AttributesJSON)
	if !ok || strings.EqualFold(attrs.speed, "fast") {
		return 0, false
	}
	tiers := attrs.servedTiers
	if len(tiers) == 0 {
		tiers = attrs.askedTiers
	}
	for _, tier := range tiers {
		switch strings.ToLower(tier) {
		case "default", "standard":
		default:
			return 0, false // "auto" too: the client does not know which tier it got
		}
	}

	fresh, read, written, writtenLong := sp.InputTokens, sp.CacheReadTokens, sp.CacheCreateTokens, int64(0)
	switch sp.Client {
	case "codex":
		// Codex sends the same counts on a log event and on a span. Pricing only
		// the log event keeps the total from doubling.
		if !strings.HasPrefix(sp.SpanID, "log-") {
			return 0, false
		}
		// Its input count includes cached and written tokens. It never asks for
		// the long lifetime.
		if attrs.codexCacheWrite != 0 {
			written = attrs.codexCacheWrite
		}
		fresh -= read + written
	case claudeClient, "pi":
		// Their input count leaves cached tokens out.
	case "agy":
		// So does this one, but it is not known whether output includes thinking.
		if sp.ReasoningTokens > 0 {
			return 0, false
		}
	default:
		if read+written+sp.ReasoningTokens > 0 {
			return 0, false // it is not known whether input and output include them
		}
	}
	if written > 0 && price.rates.cacheWriteLong > 0 && sp.Client != "codex" {
		// This model charges more for a long lifetime, and not every client says
		// which one it used.
		if !attrs.hasClaudeLongTTL {
			return 0, false
		}
		writtenLong = attrs.claudeLongWrite
		written -= writtenLong
	}
	if fresh < 0 || written < 0 || writtenLong < 0 {
		return 0, false
	}

	r := price.rates
	if price.longOver > 0 && fresh+read+written+writtenLong > price.longOver {
		r = price.long
	}
	total := 0.0
	for _, part := range []struct {
		tokens int64
		rate   float64
	}{{fresh, r.input}, {sp.OutputTokens, r.output}, {read, r.cacheRead}, {written, r.cacheWrite}, {writtenLong, r.cacheWriteLong}} {
		if part.tokens > 0 && part.rate == 0 {
			return 0, false
		}
		total += float64(part.tokens) * part.rate
	}
	return total / 1e6, total > 0
}

func findPrice(client, model string, startNs int64) (modelPrice, bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if client == "agy" {
		// agy adds the thinking level, which does not change the token price.
		for _, level := range []string{"-low", "-medium", "-xhigh", "-high"} {
			if base, ok := strings.CutSuffix(name, level); ok {
				name = base
				break
			}
		}
	}
	list, ok := pricesByModel[name]
	if !ok {
		list = pricesByModel[trimSnapshotDate(name)]
	}
	day := time.Unix(0, startNs).UTC().Format(time.DateOnly)
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].from <= day {
			return list[i], true
		}
	}
	return modelPrice{}, false
}

// trimSnapshotDate removes a trailing -YYYYMMDD or -YYYY-MM-DD.
func trimSnapshotDate(name string) string {
	for _, layout := range []string{"-20060102", "-2006-01-02"} {
		if cut := len(name) - len(layout); cut > 0 {
			if _, err := time.Parse(layout, name[cut:]); err == nil {
				return name[:cut]
			}
		}
	}
	return name
}

// priceAttrs are the attributes that change what a request costs.
type priceAttrs struct {
	speed            string
	servedTiers      []string // from the answer; they can differ from what was asked for
	askedTiers       []string // several names are in use, and all have to agree
	codexCacheWrite  int64
	claudeLongWrite  int64
	hasClaudeLongTTL bool
}

// readPriceAttrs returns false if the attributes cannot be read, because a paid
// tier could then be missed.
func readPriceAttrs(attributesJSON string) (priceAttrs, bool) {
	var a priceAttrs
	if attributesJSON == "" {
		return a, true
	}
	err := jsoncodec.DecodeObject([]byte(attributesJSON), func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "openai.response.service_tier", "gen_ai.openai.response.service_tier":
			a.servedTiers, err = appendTier(a.servedTiers, val, dt)
		case "service_tier", "openai.request.service_tier", "gen_ai.openai.request.service_tier":
			a.askedTiers, err = appendTier(a.askedTiers, val, dt)
		case "speed":
			a.speed, err = jsoncodec.String(val, dt, nil)
		case "cache_write_token_count":
			a.codexCacheWrite, err = tokenCount(val, dt)
		case "cache_creation_1h_tokens":
			a.claudeLongWrite, err = tokenCount(val, dt)
			a.hasClaudeLongTTL = err == nil && dt != jsonparser.Null
		}
		return err
	})
	return a, err == nil
}

func appendTier(tiers []string, val []byte, dt jsonparser.ValueType) ([]string, error) {
	tier, err := jsoncodec.String(val, dt, nil)
	if err != nil || tier == "" {
		return tiers, err
	}
	return append(tiers, tier), nil
}

// tokenCount reads a count sent as a number or as text.
func tokenCount(val []byte, dt jsonparser.ValueType) (int64, error) {
	if dt != jsonparser.String {
		return jsoncodec.Int64(val, dt)
	}
	text, err := jsoncodec.String(val, dt, nil)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(text, 10, 64)
}
