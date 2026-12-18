package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/bezilla/switchyard/internal/accounts"
	"github.com/bezilla/switchyard/internal/provider"
	"github.com/bezilla/switchyard/internal/router"
)

func TestCheckPrices(t *testing.T) {
	const (
		keys   = `"keys": [{"name": "a", "team": "t", "sha256": "` + "0000000000000000000000000000000000000000000000000000000000000000" + `"}]`
		reject = `"budgets": [{"team": "t", "limit_usd": 1, "period": "24h", "action": "reject"}]`
	)
	priced := provider.New(provider.Config{Name: "known", Model: "m"})
	unpriced := provider.New(provider.Config{Name: "stranger", Model: "m", Rates: provider.Rates{Unpriced: true}})

	cases := []struct {
		name      string
		provider  provider.Provider
		accounts  string
		wantErr   bool
		wantWarns int
	}{
		{"priced and enforced", priced, `{"require_key": true, ` + keys + `, ` + reject + `}`, false, 0},
		{"unpriced and nobody is budgeting", unpriced, "", false, 1},
		{"unpriced and the budget is avoidable anyway", unpriced, `{` + keys + `, ` + reject + `}`, false, 1},
		{"unpriced under a limit somebody relies on", unpriced, `{"require_key": true, ` + keys + `, ` + reject + `}`, true, 0},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			book, err := accounts.Load(tt.accounts, nil)
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			err = checkPrices([]*router.Target{{Provider: tt.provider}}, book, slog.New(slog.NewTextHandler(&logs, nil)))
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want an error: %v", err, tt.wantErr)
			}
			if got := strings.Count(logs.String(), "provider=stranger model=m"); got != tt.wantWarns {
				t.Errorf("%d warnings, want %d: %s", got, tt.wantWarns, logs.String())
			}
		})
	}
}
