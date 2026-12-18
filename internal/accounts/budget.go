package accounts

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"
)

// Action is what happens to a request once its budget is spent.
type Action string

const (
	// ActionWarn serves the request and says so.
	ActionWarn Action = "warn"

	// ActionReject refuses the request before any provider is called.
	ActionReject Action = "reject"
)

// Scope is what a budget applies to.
type Scope string

const (
	// ScopeKey budgets one key.
	ScopeKey Scope = "key"

	// ScopeTeam budgets every key on a team together.
	ScopeTeam Scope = "team"
)

// BudgetConfig is one spending limit, on a key or on a team.
type BudgetConfig struct {
	Key  string `json:"key"`
	Team string `json:"team"`

	LimitUSD float64 `json:"limit_usd"`
	Period   Period  `json:"period"`
	Action   Action  `json:"action"`

	// WarnAt is the fraction of the limit past which requests carry a warning.
	// It defaults to 1, so a warn budget warns when it is exceeded. On a reject
	// budget anything under 1 is the notice before the refusal.
	WarnAt *float64 `json:"warn_at"`
}

// Period is how often a budget starts over: a fixed window, or a calendar
// month. Windows are aligned to the UTC clock, so "24h" turns over at midnight
// and "168h" on Monday, and every replica agrees on when.
type Period struct {
	length time.Duration // zero means a calendar month
	text   string
}

const (
	monthly   = "month"
	minPeriod = time.Minute
)

// ParsePeriod reads "month" or a duration of at least a minute.
func ParsePeriod(s string) (Period, error) {
	if s == monthly {
		return Period{text: s}, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < minPeriod {
		return Period{}, fmt.Errorf("period %q must be \"month\" or a duration of at least %s, such as \"1h\" or \"24h\"", s, minPeriod)
	}
	return Period{length: d, text: s}, nil
}

// UnmarshalJSON implements json.Unmarshaler.
func (p *Period) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("period must be a string such as \"24h\" or \"month\": %w", err)
	}
	parsed, err := ParsePeriod(s)
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

// String is the period as it was written in the config.
func (p Period) String() string { return p.text }

// window returns the period containing t.
func (p Period) window(t time.Time) (start, end time.Time) {
	t = t.UTC()
	if p.length == 0 {
		start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	}
	start = t.Truncate(p.length)
	return start, start.Add(p.length)
}

// budget is one limit and what has been spent against it. Guarded by Book.mu.
type budget struct {
	scope  Scope
	name   string
	limit  float64
	warnAt float64
	action Action
	period Period

	start, end time.Time
	spent      float64

	// reserved is the worst-case cost of requests that have been admitted and
	// have not finished. See Book.Admit.
	reserved float64
	inflight int

	warned, rejected bool // already reported this period
}

func newBudget(c BudgetConfig, names, teams map[string]bool) (*budget, error) {
	b := &budget{limit: c.LimitUSD, action: c.Action, period: c.Period, warnAt: 1}
	switch {
	case (c.Key == "") == (c.Team == ""):
		return nil, fmt.Errorf("needs exactly one of key and team")
	case c.Key != "":
		if !names[c.Key] {
			return nil, fmt.Errorf("no key is named that")
		}
		b.scope, b.name = ScopeKey, c.Key
	default:
		if !teams[c.Team] {
			return nil, fmt.Errorf("no key belongs to team %q", c.Team)
		}
		b.scope, b.name = ScopeTeam, c.Team
	}
	if c.LimitUSD <= 0 {
		return nil, fmt.Errorf("%s %q: limit_usd must be greater than zero", b.scope, b.name)
	}
	if c.Period.text == "" {
		return nil, fmt.Errorf("%s %q: period is required", b.scope, b.name)
	}
	if c.Action != ActionWarn && c.Action != ActionReject {
		return nil, fmt.Errorf("%s %q: action must be %q or %q", b.scope, b.name, ActionWarn, ActionReject)
	}
	if c.WarnAt != nil {
		if *c.WarnAt <= 0 || *c.WarnAt > 1 {
			return nil, fmt.Errorf("%s %q: warn_at must be over 0 and at most 1", b.scope, b.name)
		}
		b.warnAt = *c.WarnAt
	}
	return b, nil
}

func (b *budget) appliesTo(c Caller) bool {
	if b.scope == ScopeKey {
		return b.name == c.Key
	}
	return b.name == c.Team
}

func (b *budget) sameSeries(o *budget) bool {
	return b.scope == o.scope && b.name == o.name && b.period.text == o.period.text
}

// roll starts a new period if the last one has ended. Reservations survive it:
// those requests are still running, and what they cost is charged to the period
// they finish in, which is the first moment the number is known.
//
// It only ever moves forward. A clock stepped back across a boundary would
// otherwise hand everybody a fresh budget.
func (b *budget) roll(now time.Time) {
	start, end := b.period.window(now)
	if !start.After(b.start) {
		return
	}
	b.start, b.end = start, end
	b.spent = 0
	b.warned, b.rejected = false, false
}

func (b *budget) status() Status {
	return Status{
		Scope: b.scope, Name: b.name, Period: b.period.text, Action: b.action,
		LimitUSD: b.limit, SpentUSD: b.spent, ReservedUSD: b.reserved, ResetsAt: b.end,
	}
}

// Status is a budget at one moment.
type Status struct {
	Scope       Scope     `json:"scope"`
	Name        string    `json:"name"`
	Period      string    `json:"period"`
	Action      Action    `json:"action"`
	LimitUSD    float64   `json:"limit_usd"`
	SpentUSD    float64   `json:"spent_usd"`
	ReservedUSD float64   `json:"reserved_usd"`
	ResetsAt    time.Time `json:"resets_at"`
}

// String describes the budget in one line, for a header, a log or an error.
func (s Status) String() string {
	return fmt.Sprintf("%s %s has spent $%.4f of its $%.4f budget for this period (%s), which resets at %s",
		s.Scope, s.Name, s.SpentUSD, s.LimitUSD, s.Period, s.ResetsAt.Format(time.RFC3339))
}

// ExceededError is a request refused by a budget.
type ExceededError struct {
	Status

	// Held means the money is not spent yet: it is set aside for requests still
	// running, and some of it will probably come back when they finish.
	Held bool
}

func (e *ExceededError) Error() string {
	if e.Held {
		return fmt.Sprintf("budget exceeded: %s, and the rest is held for requests in flight", e.Status)
	}
	return fmt.Sprintf("budget exceeded: %s", e.Status)
}

// Observer is told about budget events. first is true once per budget per
// period, which is the event worth a log line; every call is worth a count.
// Methods are called without locks held and must tolerate concurrent use.
type Observer interface {
	Warned(s Status, c Caller, first bool)
	Rejected(s Status, c Caller, first bool)
}

type nopObserver struct{}

func (nopObserver) Warned(Status, Caller, bool)   {}
func (nopObserver) Rejected(Status, Caller, bool) {}

// Hold is an admitted request's claim on its budgets. It must be settled
// exactly as a stream must be closed, or the claim outlives the request.
type Hold struct {
	// Warnings are the budgets already past their warning threshold.
	Warnings []Status

	book     *Book
	budgets  []*budget
	reserved float64
	once     sync.Once
}

// reached compares money with a billionth of a dollar of slack. Ten requests at
// ten cents add up to a hair under a dollar in floating point, and a budget that
// reads "$1.0000 of $1.0000" and admits one more request looks broken because it
// is.
func reached(amount, threshold float64) bool { return amount >= threshold-1e-9 }

// Admit decides whether a caller may spend, and sets aside estimate -- the most
// the request could cost -- until the returned Hold is settled. A refusal is an
// *ExceededError, and reserves nothing.
//
// What a request costs is known only once it has finished. Checking what has
// been spent and nothing else would let any number of requests through together
// on the last cent of a budget. So a request is admitted only while spending
// plus everything already set aside is under the limit, which means the limit
// can be overshot by at most the one request that crossed it, however many
// arrive at once.
//
// The alternative was to refuse any request whose own worst case does not fit in
// what is left. That never overshoots, and it strands the end of every budget:
// the worst case is max_tokens at the dearest provider's price, which most
// requests come nowhere near.
func (b *Book) Admit(c Caller, estimate float64) (*Hold, error) {
	type event struct {
		status Status
		first  bool
	}
	h := &Hold{book: b, reserved: math.Max(estimate, 0)}
	var warned []event

	b.mu.Lock()
	now := b.now()
	for _, bud := range b.budgets {
		if bud.appliesTo(c) {
			bud.roll(now)
			h.budgets = append(h.budgets, bud)
		}
	}
	// Every limit is checked before anything is reserved, so a refusal by the
	// team's budget leaves no claim behind on the key's.
	for _, bud := range h.budgets {
		if bud.action == ActionReject && reached(bud.spent+bud.reserved, bud.limit) {
			first := !bud.rejected
			bud.rejected = true
			st := bud.status()
			b.mu.Unlock()
			b.obs.Rejected(st, c, first)
			return nil, &ExceededError{Status: st, Held: !reached(st.SpentUSD, st.LimitUSD)}
		}
	}
	for _, bud := range h.budgets {
		if reached(bud.spent, bud.warnAt*bud.limit) {
			warned = append(warned, event{bud.status(), !bud.warned})
			bud.warned = true
		}
		bud.reserved += h.reserved
		bud.inflight++
	}
	b.mu.Unlock()

	for _, e := range warned {
		h.Warnings = append(h.Warnings, e.status)
		b.obs.Warned(e.status, c, e.first)
	}
	return h, nil
}

// Settle releases the hold and charges what the request actually cost. Only the
// first call counts, so a handler can defer Settle(0) to cover every way out and
// settle the real number on the way.
func (h *Hold) Settle(costUSD float64) {
	h.once.Do(func() {
		h.book.mu.Lock()
		defer h.book.mu.Unlock()
		now := h.book.now()
		for _, bud := range h.budgets {
			bud.roll(now)
			bud.spent += costUSD
			bud.inflight--
			bud.reserved = math.Max(bud.reserved-h.reserved, 0)
			if bud.inflight == 0 {
				// Adding and subtracting the same floats in a different order
				// leaves dust, and nothing running means nothing reserved.
				bud.reserved = 0
			}
		}
	})
}

// Budgets reports every budget as of now.
func (b *Book) Budgets() []Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	out := make([]Status, 0, len(b.budgets))
	for _, bud := range b.budgets {
		bud.roll(now)
		out = append(out, bud.status())
	}
	return out
}

// Rejects reports whether any budget refuses requests, as opposed to warning
// about them.
func (b *Book) Rejects() bool {
	for _, bud := range b.budgets {
		if bud.action == ActionReject {
			return true
		}
	}
	return false
}
