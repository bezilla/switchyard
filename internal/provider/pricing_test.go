package provider

import (
	"math"
	"strings"
	"testing"
)

func mustPrices(t *testing.T, spec string) Prices {
	t.Helper()
	p, err := LoadPrices(spec)
	if err != nil {
		t.Fatalf("LoadPrices: %v", err)
	}
	return p
}

func TestBuiltInPricesCoverTheShippedProviders(t *testing.T) {
	p := mustPrices(t, "")
	for _, sim := range []*Sim{Apex(1, p), Bargain(1, p), Local(1, p)} {
		if sim.Rates().Unpriced {
			t.Errorf("%s/%s has no price in the built-in table", sim.Name(), sim.Model())
		}
	}
	// A million tokens each way: the numbers docs/demo.md quotes.
	if got := p.For("apex", "apex-large").Cost(1_000_000, 1_000_000); got != 18 {
		t.Errorf("apex costs $%v for 1M in and 1M out, want $18", got)
	}

	cfgs, err := LoadUpstreams("@../../deploy/upstreams/ollama.json")
	if err != nil {
		t.Fatal(err)
	}
	if r := p.For(cfgs[0].Name, cfgs[0].Model); r.Unpriced || r.CompletionUSDPerMTok != 0 {
		t.Errorf("the shipped ollama upstream is priced %+v, want free and not unpriced", r)
	}
}

func TestOperatorPricesLayerOverTheBuiltInTable(t *testing.T) {
	p := mustPrices(t, `[
		{"provider": "apex", "model": "apex-large", "prompt_usd_per_mtok": 1, "completion_usd_per_mtok": 2},
		{"provider": "hosted", "model": "*", "prompt_usd_per_mtok": 10, "completion_usd_per_mtok": 20},
		{"provider": "hosted", "model": "big", "prompt_usd_per_mtok": 30, "completion_usd_per_mtok": 40}
	]`)

	cases := []struct {
		provider, model string
		want            Rates
	}{
		{"apex", "apex-large", Rates{PromptUSDPerMTok: 1, CompletionUSDPerMTok: 2}},            // overridden
		{"bargain", "bargain-mini", Rates{PromptUSDPerMTok: 0.25, CompletionUSDPerMTok: 1.25}}, // untouched
		{"hosted", "big", Rates{PromptUSDPerMTok: 30, CompletionUSDPerMTok: 40}},               // exact beats *
		{"hosted", "anything", Rates{PromptUSDPerMTok: 10, CompletionUSDPerMTok: 20}},
		{"local", "local-7b", Rates{}},
		{"stranger", "m", Rates{Unpriced: true}},
		{"apex", "another", Rates{Unpriced: true}},
	}
	for _, tt := range cases {
		if got := p.For(tt.provider, tt.model); got != tt.want {
			t.Errorf("For(%s, %s) = %+v, want %+v", tt.provider, tt.model, got, tt.want)
		}
	}
}

// The template people copy has to load.
func TestShippedPricingExampleParses(t *testing.T) {
	p := mustPrices(t, "@../../deploy/pricing/example.json")
	if got := p.For("hosted", "example-model"); got != (Rates{PromptUSDPerMTok: 1, CompletionUSDPerMTok: 4}) {
		t.Errorf("the example prices %+v", got)
	}
}

func TestPricingRefusesAnAmbiguousFile(t *testing.T) {
	cases := map[string]string{
		"missing output price": `[{"provider": "x", "model": "m", "prompt_usd_per_mtok": 1}]`,
		"negative price":       `[{"provider": "x", "model": "m", "prompt_usd_per_mtok": 1, "completion_usd_per_mtok": -1}]`,
		"priced twice": `[{"provider": "x", "model": "m", "prompt_usd_per_mtok": 1, "completion_usd_per_mtok": 1},
			{"provider": "x", "model": "m", "prompt_usd_per_mtok": 2, "completion_usd_per_mtok": 2}]`,
		"no model": `[{"provider": "x", "prompt_usd_per_mtok": 1, "completion_usd_per_mtok": 1}]`,
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadPrices(spec); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// Rates used to live on the upstream. An old config has to be told where they
// went, or its model quietly becomes unpriced.
func TestUpstreamRatesPointAtThePricingFile(t *testing.T) {
	_, err := LoadUpstreams(`[{"name": "v", "base_url": "http://x/v1", "model": "m", "rates": {"prompt_usd_per_mtok": 1}}]`)
	if err == nil || !strings.Contains(err.Error(), "-pricing") {
		t.Fatalf("err = %v, want one naming the pricing file", err)
	}
}

func TestUnpricedIsNeverMistakenForFree(t *testing.T) {
	unpriced := Rates{Unpriced: true}

	u := unpriced.Usage(100, 200)
	if !u.Unpriced || u.PromptTokens != 100 || u.CompletionTokens != 200 {
		t.Errorf("usage = %+v, want the tokens kept and the cost marked unknown", u)
	}
	if free := (Rates{}).Usage(100, 200); free.Unpriced {
		t.Error("a free provider was marked unpriced")
	}

	req := Request{Prompt: "12345678", MaxTokens: 100}
	if got := unpriced.EstimateFor(req); !math.IsInf(got, 1) {
		t.Errorf("estimate = %v, want +Inf so cost routing tries it last", got)
	}

	// 2 prompt tokens at $3 and 100 completion tokens at $15, per million.
	dear := Rates{PromptUSDPerMTok: 3, CompletionUSDPerMTok: 15}
	if got, want := WorstCase(req, Rates{}, dear, unpriced), 0.001506; !closeTo(got, want) {
		t.Errorf("worst case = %v, want %v", got, want)
	}
}
