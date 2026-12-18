package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Obviously not secrets, and long enough to pass for keys.
const (
	checkoutKey = "not-a-secret-checkout-demo"
	researchKey = "not-a-secret-research-demo"
)

func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func testConfig() Config {
	return Config{Keys: []KeyConfig{
		{Name: "checkout-api", Team: "checkout", SHA256: hashOf(checkoutKey)},
		{Name: "notebooks", Team: "research", SHA256: hashOf(researchKey)},
	}}
}

func mustBook(t *testing.T, cfg Config, obs Observer) *Book {
	t.Helper()
	b, err := New(cfg, obs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return b
}

func TestIdentify(t *testing.T) {
	checkout := Caller{Key: "checkout-api", Team: "checkout"}

	cases := []struct {
		name          string
		authorization string
		want          Caller
		required      error // with require_key
	}{
		{"a configured key", "Bearer " + checkoutKey, checkout, nil},
		{"the scheme is case-insensitive", "bearer  " + checkoutKey + " ", checkout, nil},
		{"no header", "", Anonymous, ErrMissingKey},
		{"an empty token", "Bearer ", Anonymous, ErrMissingKey},
		{"another scheme is not a key", "Basic dXNlcjpwYXNz", Anonymous, ErrMissingKey},
		{"a key nobody configured", "Bearer unused", Unknown, ErrUnknownKey},
		{"a prefix of a real key", "Bearer " + checkoutKey[:20], Unknown, ErrUnknownKey},
		// Somebody who has read the config file has the hash, not the key.
		{"the hash of a real key", "Bearer " + hashOf(checkoutKey), Unknown, ErrUnknownKey},
		// The reserved and configured names are public, and are not keys.
		{"the name of a real key", "Bearer checkout-api", Unknown, ErrUnknownKey},
	}

	open := mustBook(t, testConfig(), nil)
	strictCfg := testConfig()
	strictCfg.RequireKey = true
	strict := mustBook(t, strictCfg, nil)

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := open.Identify(tt.authorization)
			if err != nil || got != tt.want {
				t.Errorf("by default: %+v, %v; want %+v", got, err, tt.want)
			}
			got, err = strict.Identify(tt.authorization)
			if !errors.Is(err, tt.required) {
				t.Errorf("with require_key: err = %v, want %v", err, tt.required)
			}
			if tt.required == nil && got != tt.want {
				t.Errorf("with require_key: %+v, want %+v", got, tt.want)
			}
		})
	}
}

// However many different keys strangers present, they are one caller, because
// the caller becomes a metric label.
func TestUnknownKeysAreOneCaller(t *testing.T) {
	b := mustBook(t, testConfig(), nil)
	seen := map[Caller]int{}
	for i := range 500 {
		c, err := b.Identify(fmt.Sprintf("Bearer guess-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		seen[c]++
	}
	if len(seen) != 1 || seen[Unknown] != 500 {
		t.Errorf("500 unrecognized keys became %d callers: %v", len(seen), seen)
	}
}

func TestKeyFromTheEnvironment(t *testing.T) {
	// The trailing newline is what a secret mounted from a file looks like.
	t.Setenv("TEST_GATEWAY_KEY", checkoutKey+"\n")
	b := mustBook(t, Config{Keys: []KeyConfig{{Name: "ci", Team: "platform", KeyEnv: "TEST_GATEWAY_KEY"}}}, nil)

	got, err := b.Identify("Bearer " + checkoutKey)
	if want := (Caller{Key: "ci", Team: "platform"}); err != nil || got != want {
		t.Errorf("Identify = %+v, %v; want %+v", got, err, want)
	}
}

// A config mistake must stop the gateway, and must not print what was typed:
// the likeliest mistake is the raw key in the wrong field.
func TestBadConfigIsRefusedWithoutEchoingIt(t *testing.T) {
	const pasted = "Not-A-Secret-But-Pretend-It-Is-One"
	t.Setenv("TEST_SHORT_KEY", "hunter2hunter2")
	t.Setenv("TEST_EMPTY_KEY", "")
	ok := hashOf("x")

	cases := map[string]Config{
		"raw key as the hash":      {Keys: []KeyConfig{{Name: "a", Team: "t", SHA256: pasted}}},
		"raw key as the name":      {Keys: []KeyConfig{{Name: pasted, Team: "t", SHA256: ok}}},
		"raw key as the team":      {Keys: []KeyConfig{{Name: "a", Team: pasted, SHA256: ok}}},
		"raw key as the budget":    {Budgets: []BudgetConfig{{Key: pasted, LimitUSD: 1, Action: ActionWarn}}},
		"neither hash nor env":     {Keys: []KeyConfig{{Name: "a", Team: "t"}}},
		"both hash and env":        {Keys: []KeyConfig{{Name: "a", Team: "t", SHA256: ok, KeyEnv: "TEST_SHORT_KEY"}}},
		"empty env":                {Keys: []KeyConfig{{Name: "a", Team: "t", KeyEnv: "TEST_EMPTY_KEY"}}},
		"guessable env":            {Keys: []KeyConfig{{Name: "a", Team: "t", KeyEnv: "TEST_SHORT_KEY"}}},
		"one key, two names":       {Keys: []KeyConfig{{Name: "a", Team: "t", SHA256: ok}, {Name: "b", Team: "t", SHA256: ok}}},
		"one name, two keys":       {Keys: []KeyConfig{{Name: "a", Team: "t", SHA256: ok}, {Name: "a", Team: "t", SHA256: hashOf("y")}}},
		"a reserved name":          {Keys: []KeyConfig{{Name: "anonymous", Team: "t", SHA256: ok}}},
		"a reserved team":          {Keys: []KeyConfig{{Name: "a", Team: "unknown", SHA256: ok}}},
		"required with no keys":    {RequireKey: true},
		"a synthetic-looking name": {Keys: []KeyConfig{{Name: "loadgen-a", Team: "t", SHA256: ok}}},
		"a synthetic-looking team": {Keys: []KeyConfig{{Name: "a", Team: "loadgen-a", SHA256: ok}}},
		"a synthetic zero share":   {Synthetic: []SyntheticConfig{{Name: "a"}}},
		"a synthetic name twice":   {Synthetic: []SyntheticConfig{{Name: "a", Share: 1}, {Name: "a", Share: 1}}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := New(cfg, nil)
			if err == nil {
				t.Fatal("accepted")
			}
			for _, secret := range []string{pasted, "hunter2"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error repeats what was pasted: %v", err)
				}
			}
		})
	}
}

// There is nowhere in the file to write a raw key, and trying is an error
// rather than an ignored field.
func TestThereIsNoFieldForARawKey(t *testing.T) {
	_, err := Load(`{"keys": [{"name": "a", "team": "t", "key": "`+checkoutKey+`"}]}`, nil)
	if err == nil {
		t.Fatal("a raw key in the config file was accepted")
	}
	if strings.Contains(err.Error(), checkoutKey) {
		t.Errorf("the error repeats the key: %v", err)
	}
}

func TestEmptySpecIsAnOpenBook(t *testing.T) {
	b, err := Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := b.Identify("")
	if err != nil || c != Anonymous {
		t.Fatalf("Identify = %+v, %v; want anonymous", c, err)
	}
	h, err := b.Admit(c, 1e9)
	if err != nil || len(h.Warnings) != 0 {
		t.Fatalf("Admit = %+v, %v; want admitted with no warnings", h, err)
	}
	h.Settle(1e9)
}

// The demo's accounts file and the script that uses it are published together,
// and have to keep agreeing about what the keys are.
func TestShippedDemoAccounts(t *testing.T) {
	b, err := Load("@../../deploy/accounts/demo.json", nil)
	if err != nil {
		t.Fatalf("the shipped demo accounts do not parse: %v", err)
	}
	want := map[string]string{"notebooks": "research", "plan-review": "platform"}
	if b.Keys() != len(want) {
		t.Errorf("%d keys, want %d", b.Keys(), len(want))
	}
	for key, team := range want {
		got, err := b.Identify("Bearer switchyard-demo-key-" + key)
		if err != nil || got != (Caller{Key: key, Team: team}) {
			t.Errorf("the published key for %s identifies %+v, %v", key, got, err)
		}
	}
	if b.RequireKey() {
		t.Error("the demo must keep serving a curl with no key")
	}
	if !b.Rejects() {
		t.Error("the demo should have a budget that refuses something")
	}
}
