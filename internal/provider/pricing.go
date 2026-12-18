package provider

import (
	_ "embed" // the built-in price table
	"fmt"
	"math"
	"strings"

	"github.com/bezilla/switchyard/internal/config"
)

//go:embed pricing.json
var builtinPricing string

// anyModel prices every model a provider serves.
const anyModel = "*"

// Prices is the one place a provider and model are given a price. Providers are
// handed their rates from it when they are built, and nothing else in the
// gateway holds a number in dollars.
type Prices struct {
	byModel map[priceKey]Rates
}

type priceKey struct{ provider, model string }

// priceEntry is one line of the pricing file. The two prices are pointers so
// that leaving one out is an error: a forgotten output price read as zero would
// understate the larger half of every bill.
type priceEntry struct {
	Provider             string   `json:"provider"`
	Model                string   `json:"model"`
	PromptUSDPerMTok     *float64 `json:"prompt_usd_per_mtok"`
	CompletionUSDPerMTok *float64 `json:"completion_usd_per_mtok"`

	// Source and AsOf record where a price came from and when. The gateway does
	// nothing with them; the person deciding whether a price is stale does.
	Source string `json:"source"`
	AsOf   string `json:"as_of"`
}

// LoadPrices returns the built-in table with the operator's pricing document
// layered on top. The spec is inline JSON or @path, and empty means the
// built-in table alone.
//
// Layered rather than replaced, because the simulated providers are always in
// the routing table: replacing would make everyone who prices one real model
// copy four entries they do not care about, and an omission there would quietly
// turn the demo's spend to unpriced.
func LoadPrices(spec string) (Prices, error) {
	p := Prices{byModel: make(map[priceKey]Rates)}
	if err := p.merge(builtinPricing); err != nil {
		return Prices{}, fmt.Errorf("built-in prices: %w", err)
	}
	if err := p.merge(spec); err != nil {
		return Prices{}, err
	}
	return p, nil
}

func (p Prices) merge(spec string) error {
	var entries []priceEntry
	if _, err := config.Decode(spec, "pricing", &entries); err != nil {
		return err
	}
	seen := make(map[priceKey]bool, len(entries))
	for i, e := range entries {
		k := priceKey{strings.TrimSpace(e.Provider), strings.TrimSpace(e.Model)}
		if k.provider == "" || k.model == "" {
			return fmt.Errorf("pricing entry %d: provider and model are required", i)
		}
		if seen[k] {
			return fmt.Errorf("pricing: %s/%s is priced twice", k.provider, k.model)
		}
		seen[k] = true
		if e.PromptUSDPerMTok == nil || e.CompletionUSDPerMTok == nil {
			return fmt.Errorf("pricing: %s/%s needs both prompt_usd_per_mtok and completion_usd_per_mtok; "+
				"write 0 if it is free", k.provider, k.model)
		}
		r := Rates{PromptUSDPerMTok: *e.PromptUSDPerMTok, CompletionUSDPerMTok: *e.CompletionUSDPerMTok}
		if r.PromptUSDPerMTok < 0 || r.CompletionUSDPerMTok < 0 {
			return fmt.Errorf("pricing: %s/%s has a negative price", k.provider, k.model)
		}
		p.byModel[k] = r
	}
	return nil
}

// For returns the price of a model on a provider: an exact entry, then the
// provider's "*" entry, then Rates marked Unpriced.
//
// An unknown model is not an error, because a gateway that will not start until
// somebody has looked up a price is a gateway people give a made-up price. It is
// not zero either: zero is a claim, and it is the claim that makes an expensive
// model look free on every panel and sort first under cost routing.
func (p Prices) For(provider, model string) Rates {
	if r, ok := p.byModel[priceKey{provider, model}]; ok {
		return r
	}
	if r, ok := p.byModel[priceKey{provider, anyModel}]; ok {
		return r
	}
	return Rates{Unpriced: true}
}

// WorstCase is the most a request could cost if it went to the dearest of the
// given rates and ran to its token cap. Unpriced rates are skipped: there is no
// number to compare.
func WorstCase(req Request, rates ...Rates) float64 {
	worst := 0.0
	for _, r := range rates {
		if !r.Unpriced {
			worst = math.Max(worst, r.EstimateFor(req))
		}
	}
	return worst
}
