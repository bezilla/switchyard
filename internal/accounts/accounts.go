// Package accounts knows who is calling the gateway and what they may spend.
//
// It does two jobs that only make sense together: it turns a presented gateway
// key into a name and a team, and it holds the budgets those names and teams
// spend against. It knows nothing about HTTP, providers or metrics.
//
// The raw key exists here for as long as it takes to hash it. Everything that
// leaves this package -- callers, statuses, errors -- carries names from the
// config file and nothing the caller sent.
package accounts

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bezilla/switchyard/internal/config"
)

// Caller is who a request is attributed to. Both fields come from the config
// file or from the reserved names below, so using them as metric labels cannot
// create more series than the operator wrote down.
type Caller struct {
	// Key is the configured name of the key, never the key.
	Key  string
	Team string
}

// The reserved callers. Each is both a key name and a team name, so spend
// nobody claimed still lands in a named series, and a budget can be put on it.
var (
	// Anonymous is a request that presented no key.
	Anonymous = Caller{Key: "anonymous", Team: "anonymous"}

	// Unknown is a request that presented a key the gateway does not have. All
	// of them share this one name: a series per unrecognized key would let
	// anybody with curl grow the metrics without limit.
	Unknown = Caller{Key: "unknown", Team: "unknown"}

	// Loadgen is the built-in load generator, when the config does not divide
	// its traffic up.
	Loadgen = Caller{Key: "loadgen", Team: "loadgen"}
)

// syntheticPrefix starts the name of every caller the load generator acts as.
// No key or team may use it, so generated traffic cannot be read as somebody's
// usage or spend somebody's budget, whatever the config says.
const syntheticPrefix = "loadgen-"

// Config is the -accounts document.
type Config struct {
	// RequireKey refuses requests with a missing or unrecognized key. Off by
	// default, which attributes them to Anonymous and Unknown instead.
	RequireKey bool `json:"require_key"`

	Keys    []KeyConfig    `json:"keys"`
	Budgets []BudgetConfig `json:"budgets"`

	// Synthetic divides the load generator's traffic between several callers,
	// so that a demo has more than one line on its spend panels.
	Synthetic []SyntheticConfig `json:"synthetic"`
}

// SyntheticConfig is one caller the load generator acts as. The name "checkout"
// appears everywhere as the key and team "loadgen-checkout".
type SyntheticConfig struct {
	Name string `json:"name"`

	// Share is this caller's part of the traffic, relative to the others'.
	Share int `json:"share"`
}

// KeyConfig names one gateway key and says whose it is. The key itself has
// nowhere to go in this file: it is given as a hash, or as the name of an
// environment variable.
type KeyConfig struct {
	Name string `json:"name"`
	Team string `json:"team"`

	// SHA256 is the hex digest of the key. Unsalted and fast on purpose: that
	// is fine for a long random key and useless for a password, so generate
	// keys rather than choosing them.
	SHA256 string `json:"sha256"`

	// KeyEnv names an environment variable holding the key.
	KeyEnv string `json:"key_env"`
}

// Share is a caller and its weight in the load generator's traffic.
type Share struct {
	Caller Caller
	Weight int
}

// minKeyLength refuses keys from the environment that are short enough to
// guess. A hash cannot be checked this way; the documentation says so.
const minKeyLength = 16

// validName keeps names usable as metric labels and header values.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

type account struct {
	caller Caller
	digest [sha256.Size]byte
}

// Book is the gateway's accounts: its keys and its budgets. Safe for concurrent
// use.
type Book struct {
	requireKey bool
	accounts   []account
	shares     []Share

	now func() time.Time
	obs Observer

	mu      sync.Mutex
	budgets []*budget
}

// Load parses the -accounts specification and builds the book. An empty
// specification is a book with no keys and no budgets: everybody is welcome,
// and everybody is anonymous.
func Load(spec string, obs Observer) (*Book, error) {
	var cfg Config
	if _, err := config.Decode(spec, "accounts", &cfg); err != nil {
		return nil, err
	}
	return New(cfg, obs)
}

// New builds a book from config, resolving each key_env from the environment.
// obs may be nil.
func New(cfg Config, obs Observer) (*Book, error) {
	if obs == nil {
		obs = nopObserver{}
	}
	b := &Book{requireKey: cfg.RequireKey, now: time.Now, obs: obs}

	names := map[string]bool{Anonymous.Key: true, Unknown.Key: true, Loadgen.Key: true}
	teams := map[string]bool{Anonymous.Team: true, Unknown.Team: true, Loadgen.Team: true}
	reserved := map[string]bool{Anonymous.Team: true, Unknown.Team: true, Loadgen.Team: true}

	for i, k := range cfg.Keys {
		if !validName.MatchString(k.Name) {
			// The value is not repeated. The likeliest thing to be pasted into
			// the wrong field of this file is the key.
			return nil, fmt.Errorf("accounts: keys[%d]: name must match %s", i, validName)
		}
		if !validName.MatchString(k.Team) {
			return nil, fmt.Errorf("accounts: key %q: team must match %s", k.Name, validName)
		}
		if names[k.Name] {
			return nil, fmt.Errorf("accounts: key name %q is reserved or used twice", k.Name)
		}
		if reserved[k.Team] {
			return nil, fmt.Errorf("accounts: key %q: team name %q is reserved", k.Name, k.Team)
		}
		if strings.HasPrefix(k.Name, syntheticPrefix) || strings.HasPrefix(k.Team, syntheticPrefix) {
			return nil, fmt.Errorf("accounts: key %q: names starting with %q are for generated traffic", k.Name, syntheticPrefix)
		}
		digest, err := k.digest()
		if err != nil {
			return nil, err
		}
		for _, other := range b.accounts {
			if other.digest == digest {
				return nil, fmt.Errorf("accounts: keys %q and %q are the same key", other.caller.Key, k.Name)
			}
		}

		names[k.Name], teams[k.Team] = true, true
		b.accounts = append(b.accounts, account{caller: Caller{Key: k.Name, Team: k.Team}, digest: digest})
	}

	for i, s := range cfg.Synthetic {
		if !validName.MatchString(s.Name) {
			return nil, fmt.Errorf("accounts: synthetic[%d]: name must match %s", i, validName)
		}
		if s.Share <= 0 {
			return nil, fmt.Errorf("accounts: synthetic %q: share must be greater than zero", s.Name)
		}
		name := syntheticPrefix + s.Name
		if names[name] {
			return nil, fmt.Errorf("accounts: synthetic %q is listed twice", s.Name)
		}
		names[name], teams[name] = true, true
		b.shares = append(b.shares, Share{Caller: Caller{Key: name, Team: name}, Weight: s.Share})
	}

	if cfg.RequireKey && len(b.accounts) == 0 {
		return nil, errors.New("accounts: require_key is set and no keys are configured; nobody could call the gateway")
	}

	for i, bc := range cfg.Budgets {
		bud, err := newBudget(bc, names, teams)
		if err != nil {
			return nil, fmt.Errorf("accounts: budgets[%d]: %w", i, err)
		}
		for _, other := range b.budgets {
			if other.sameSeries(bud) {
				return nil, fmt.Errorf("accounts: budgets[%d]: %s %q already has a %s budget",
					i, bud.scope, bud.name, bud.period)
			}
		}
		b.budgets = append(b.budgets, bud)
	}
	return b, nil
}

func (k KeyConfig) digest() ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	switch {
	case (k.SHA256 == "") == (k.KeyEnv == ""):
		return digest, fmt.Errorf("accounts: key %q needs exactly one of sha256 and key_env", k.Name)

	case k.KeyEnv != "":
		// Trimmed because secrets mounted from files tend to end in a newline
		// that nobody can send in a header.
		key := strings.TrimSpace(os.Getenv(k.KeyEnv))
		if key == "" {
			return digest, fmt.Errorf("accounts: key %q: %s is empty", k.Name, k.KeyEnv)
		}
		if len(key) < minKeyLength {
			return digest, fmt.Errorf("accounts: key %q: %s holds fewer than %d characters", k.Name, k.KeyEnv, minKeyLength)
		}
		return sha256.Sum256([]byte(key)), nil

	default:
		raw, err := hex.DecodeString(k.SHA256)
		if err != nil || len(raw) != len(digest) {
			// Not repeated, and the decoder's own message is dropped too: it
			// quotes the offending byte, and this is where a raw key would be
			// pasted by mistake.
			return digest, fmt.Errorf("accounts: key %q: sha256 must be 64 hex characters", k.Name)
		}
		copy(digest[:], raw)
		return digest, nil
	}
}

// Why a request was refused before it was attributed to anybody.
var (
	// ErrMissingKey is a request with no key while keys are required.
	ErrMissingKey = errors.New("a gateway key is required: send it as an Authorization bearer token")

	// ErrUnknownKey is a request whose key is not configured, while keys are
	// required.
	ErrUnknownKey = errors.New("the gateway key is not recognized")
)

// Identify attributes a request from its Authorization header.
//
// Without RequireKey a missing or unrecognized key is not an error. That is
// what keeps the demo a bare curl, and it is also what OpenAI client libraries
// need: they refuse to start without some key, so a great many of them send a
// placeholder.
func (b *Book) Identify(authorization string) (Caller, error) {
	key := bearer(authorization)
	if key == "" {
		if b.requireKey {
			return Caller{}, ErrMissingKey
		}
		return Anonymous, nil
	}

	// Digests are compared rather than keys, in constant time and without
	// stopping at the first match. Hashing alone already denies a caller any
	// useful timing signal; doing the comparison properly as well costs nothing
	// and means nobody has to re-derive that argument.
	digest := sha256.Sum256([]byte(key))
	found := -1
	for i := range b.accounts {
		if subtle.ConstantTimeCompare(digest[:], b.accounts[i].digest[:]) == 1 {
			found = i
		}
	}
	if found >= 0 {
		return b.accounts[found].caller, nil
	}
	if b.requireKey {
		return Caller{}, ErrUnknownKey
	}
	return Unknown, nil
}

// bearer extracts a bearer token. Any other scheme counts as no key at all:
// Basic credentials belong to whatever proxy is in front of the gateway.
func bearer(authorization string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// RequireKey reports whether unattributed requests are refused.
func (b *Book) RequireKey() bool { return b.requireKey }

// Keys reports how many keys are configured.
func (b *Book) Keys() int { return len(b.accounts) }

// SyntheticShares lists the callers the load generator should act as.
func (b *Book) SyntheticShares() []Share { return append([]Share(nil), b.shares...) }
