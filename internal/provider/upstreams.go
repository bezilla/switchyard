package provider

import (
	"fmt"
	"os"

	"github.com/bezilla/switchyard/internal/config"
)

// LoadUpstreams parses the -upstreams specification: a JSON list of
// UpstreamConfig, inline or as @path. See config.Decode for the rules.
//
// An empty specification is not an error: no upstreams configured is the
// default and the whole point of the simulated providers.
func LoadUpstreams(spec string) ([]UpstreamConfig, error) {
	var cfgs []UpstreamConfig
	if _, err := config.Decode(spec, "upstreams", &cfgs); err != nil {
		return nil, err
	}

	seen := make(map[string]bool, len(cfgs))
	for _, c := range cfgs {
		if seen[c.Name] {
			return nil, fmt.Errorf("duplicate upstream name %q", c.Name)
		}
		seen[c.Name] = true
		// Two places to write a price is two answers to what something cost.
		if len(c.Rates) > 0 {
			return nil, fmt.Errorf("upstream %q: rates are no longer set here; price %s/%s in the pricing file "+
				"instead (-pricing, see docs/cost-controls.md)", c.Name, c.Name, c.Model)
		}
	}
	return cfgs, nil
}

// BuildUpstreams turns parsed config into providers, resolving each API key
// from the environment variable the config names and each price from prices.
//
// reserved holds names already taken by the simulated providers. A collision is
// rejected rather than resolved, because two providers sharing a name would
// merge into one series on every metric and one line in every dashboard, and
// the failure would look like a routing bug.
func BuildUpstreams(cfgs []UpstreamConfig, reserved []string, prices Prices) ([]*Upstream, error) {
	taken := make(map[string]bool, len(reserved))
	for _, n := range reserved {
		taken[n] = true
	}

	out := make([]*Upstream, 0, len(cfgs))
	for _, cfg := range cfgs {
		if taken[cfg.Name] {
			return nil, fmt.Errorf("upstream %q collides with an existing provider name", cfg.Name)
		}
		taken[cfg.Name] = true

		var key string
		if cfg.APIKeyEnv != "" {
			key = os.Getenv(cfg.APIKeyEnv)
			if key == "" {
				return nil, fmt.Errorf("upstream %q: %s is empty", cfg.Name, cfg.APIKeyEnv)
			}
		}
		up, err := NewUpstream(cfg, key, prices.For(cfg.Name, cfg.Model))
		if err != nil {
			return nil, err
		}
		out = append(out, up)
	}
	return out, nil
}
