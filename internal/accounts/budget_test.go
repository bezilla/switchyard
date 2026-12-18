package accounts

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	checkout = Caller{Key: "checkout-api", Team: "checkout"}
	research = Caller{Key: "notebooks", Team: "research"}
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

type countingObserver struct {
	warned, rejected, firstWarned, firstRejected atomic.Int64
}

func (o *countingObserver) Warned(_ Status, _ Caller, first bool) {
	o.warned.Add(1)
	if first {
		o.firstWarned.Add(1)
	}
}

func (o *countingObserver) Rejected(_ Status, _ Caller, first bool) {
	o.rejected.Add(1)
	if first {
		o.firstRejected.Add(1)
	}
}

func period(t *testing.T, s string) Period {
	t.Helper()
	p, err := ParsePeriod(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// budgetBook is a book with a clock the test holds.
func budgetBook(t *testing.T, obs Observer, budgets ...BudgetConfig) (*Book, *time.Time) {
	t.Helper()
	cfg := testConfig()
	cfg.Budgets = budgets
	b := mustBook(t, cfg, obs)
	now := time.Date(2030, time.March, 14, 15, 9, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	return b, &now
}

// spend runs one request through the book and fails the test if it is refused.
func spend(t *testing.T, b *Book, c Caller, cost float64) *Hold {
	t.Helper()
	h, err := b.Admit(c, cost)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	h.Settle(cost)
	return h
}

func TestRejectBudget(t *testing.T) {
	obs := &countingObserver{}
	warnAt := 0.5
	b, _ := budgetBook(t, obs, BudgetConfig{
		Team: "research", LimitUSD: 1, Period: period(t, "1h"), Action: ActionReject, WarnAt: &warnAt,
	})

	if h := spend(t, b, research, 0.4); len(h.Warnings) != 0 {
		t.Errorf("warned at $0 of $1: %v", h.Warnings)
	}
	if h := spend(t, b, research, 0.2); len(h.Warnings) != 0 {
		t.Errorf("warned at $0.40 of $1, threshold 50%%: %v", h.Warnings)
	}
	h := spend(t, b, research, 0.5)
	if len(h.Warnings) != 1 || !near(h.Warnings[0].SpentUSD, 0.6) {
		t.Errorf("warnings = %v, want one at $0.60", h.Warnings)
	}

	// $1.10 spent: the request that crossed the limit was served, and the next
	// is not.
	_, err := b.Admit(research, 0.01)
	var exceeded *ExceededError
	if !errors.As(err, &exceeded) {
		t.Fatalf("err = %v, want *ExceededError", err)
	}
	if exceeded.Name != "research" || !near(exceeded.SpentUSD, 1.1) || exceeded.Held {
		t.Errorf("exceeded = %+v, want research at $1.10 and nothing held", exceeded)
	}
	if want := time.Date(2030, time.March, 14, 16, 0, 0, 0, time.UTC); !exceeded.ResetsAt.Equal(want) {
		t.Errorf("resets at %s, want %s", exceeded.ResetsAt, want)
	}

	// Another team is not affected, and neither is the refused request charged.
	spend(t, b, checkout, 5)
	if got := b.Budgets()[0]; !near(got.SpentUSD, 1.1) || got.ReservedUSD != 0 {
		t.Errorf("after a refusal: %+v, want $1.10 spent and nothing reserved", got)
	}

	_, _ = b.Admit(research, 0.01)
	if w, r := obs.warned.Load(), obs.rejected.Load(); w != 1 || r != 2 {
		t.Errorf("observed %d warnings and %d rejections, want 1 and 2", w, r)
	}
	if got := obs.firstRejected.Load(); got != 1 {
		t.Errorf("%d rejections were reported as the first of the period, want 1", got)
	}
}

func TestWarnBudgetNeverRefuses(t *testing.T) {
	obs := &countingObserver{}
	b, _ := budgetBook(t, obs, BudgetConfig{Key: "checkout-api", LimitUSD: 1, Period: period(t, "1h"), Action: ActionWarn})

	for range 5 {
		spend(t, b, checkout, 0.5)
	}
	// Requests three, four and five each started with the limit already spent.
	if got := obs.warned.Load(); got != 3 {
		t.Errorf("%d warnings, want 3", got)
	}
	if got := obs.firstWarned.Load(); got != 1 {
		t.Errorf("%d first warnings, want 1", got)
	}
	if got := b.Budgets()[0].SpentUSD; !near(got, 2.5) {
		t.Errorf("spent = %v, want 2.5: a warn budget keeps counting past its limit", got)
	}
}

// A key can be inside its own budget and over its team's. The refusal must not
// leave a claim on the one that would have allowed it.
func TestKeyAndTeamBudgetsBothApply(t *testing.T) {
	b, _ := budgetBook(t, nil,
		BudgetConfig{Key: "notebooks", LimitUSD: 10, Period: period(t, "1h"), Action: ActionReject},
		BudgetConfig{Team: "research", LimitUSD: 1, Period: period(t, "24h"), Action: ActionReject},
	)
	spend(t, b, research, 1)

	_, err := b.Admit(research, 0.5)
	var exceeded *ExceededError
	if !errors.As(err, &exceeded) || exceeded.Scope != ScopeTeam {
		t.Fatalf("err = %v, want the team budget to refuse", err)
	}
	for _, st := range b.Budgets() {
		if !near(st.SpentUSD, 1) || st.ReservedUSD != 0 {
			t.Errorf("%s %s: spent $%v reserved $%v, want $1 and nothing", st.Scope, st.Name, st.SpentUSD, st.ReservedUSD)
		}
	}
}

// The race this package exists to win. Every request asks before any has paid,
// which is what a burst looks like, and checking only what has been spent would
// admit all of them.
func TestConcurrentRequestsCannotOverrunABudget(t *testing.T) {
	const (
		limit    = 1.0
		cost     = 0.1
		requests = 200
	)
	b, _ := budgetBook(t, nil, BudgetConfig{Team: "research", LimitUSD: limit, Period: period(t, "1h"), Action: ActionReject})

	var (
		wg       sync.WaitGroup
		admitted atomic.Int64
		refused  atomic.Int64
		asked    sync.WaitGroup
	)
	asked.Add(requests)
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := b.Admit(research, cost)
			asked.Done()
			if err != nil {
				refused.Add(1)
				return
			}
			admitted.Add(1)
			asked.Wait() // nobody pays until everybody has asked
			h.Settle(cost)
		}()
	}
	wg.Wait()

	if got := admitted.Load(); got != 10 || refused.Load() != requests-10 {
		t.Errorf("admitted %d of %d at $%v against $%v, want exactly 10", got, requests, cost, limit)
	}
	st := b.Budgets()[0]
	if !near(st.SpentUSD, limit) {
		t.Errorf("spent $%v against $%v", st.SpentUSD, limit)
	}
	if st.ReservedUSD != 0 {
		t.Errorf("reserved = %v with nothing running, want exactly 0", st.ReservedUSD)
	}
}

// Money held for requests in flight comes back when they cost less than their
// worst case, and the refusal says that is what happened.
func TestHeldBudgetIsReleased(t *testing.T) {
	b, _ := budgetBook(t, nil, BudgetConfig{Team: "research", LimitUSD: 1, Period: period(t, "1h"), Action: ActionReject})

	running, err := b.Admit(research, 5)
	if err != nil {
		t.Fatalf("a request whose worst case exceeds the limit should run when nothing else is: %v", err)
	}
	_, err = b.Admit(research, 0.1)
	var exceeded *ExceededError
	if !errors.As(err, &exceeded) || !exceeded.Held || exceeded.SpentUSD != 0 {
		t.Fatalf("err = %v, want a refusal that says the money is held", err)
	}

	running.Settle(0.25)
	running.Settle(99) // a deferred second settle must not charge again
	if st := b.Budgets()[0]; !near(st.SpentUSD, 0.25) || st.ReservedUSD != 0 {
		t.Errorf("after settling: %+v, want $0.25 spent and nothing reserved", st)
	}
	spend(t, b, research, 0.1)
}

func TestPeriodRollover(t *testing.T) {
	obs := &countingObserver{}
	b, now := budgetBook(t, obs, BudgetConfig{Team: "research", LimitUSD: 1, Period: period(t, "1h"), Action: ActionReject})

	spend(t, b, research, 1)
	if _, err := b.Admit(research, 0.1); err == nil {
		t.Fatal("admitted over the limit")
	}

	*now = now.Add(51 * time.Minute) // 16:00, the boundary itself
	running, err := b.Admit(research, 0.3)
	if err != nil {
		t.Fatalf("the new period did not start at the boundary: %v", err)
	}

	// Started in one period, finished in the next: charged where it finished,
	// with its reservation carried over rather than forgotten.
	*now = now.Add(time.Hour)
	if st := b.Budgets()[0]; st.SpentUSD != 0 || !near(st.ReservedUSD, 0.3) {
		t.Errorf("after rollover: %+v, want nothing spent and $0.30 still reserved", st)
	}
	running.Settle(0.2)
	if st := b.Budgets()[0]; !near(st.SpentUSD, 0.2) || st.ReservedUSD != 0 {
		t.Errorf("after settling: %+v, want $0.20 spent", st)
	}

	// A clock stepped backward must not hand out a fresh budget.
	*now = now.Add(-90 * time.Minute)
	if st := b.Budgets()[0]; !near(st.SpentUSD, 0.2) {
		t.Errorf("after the clock went backward: spent $%v, want $0.20", st.SpentUSD)
	}

	// The first rejection of each period is reported as one.
	*now = now.Add(90 * time.Minute)
	spend(t, b, research, 1)
	_, _ = b.Admit(research, 0.1)
	if got := obs.firstRejected.Load(); got != 2 {
		t.Errorf("%d first rejections over two periods, want 2", got)
	}
}

func TestPeriodWindows(t *testing.T) {
	// A Thursday, and deliberately not in UTC: 23:30 in New York is the next
	// day, and here the next month, where the budget is kept.
	at := time.Date(2030, time.January, 31, 23, 30, 0, 0, time.FixedZone("EST", -5*3600))
	utc := func(m time.Month, d, h, mins int) time.Time { return time.Date(2030, m, d, h, mins, 0, 0, time.UTC) }

	cases := []struct {
		period     string
		start, end time.Time
	}{
		{"5m", utc(time.February, 1, 4, 30), utc(time.February, 1, 4, 35)},
		{"24h", utc(time.February, 1, 0, 0), utc(time.February, 2, 0, 0)},
		{"168h", utc(time.January, 28, 0, 0), utc(time.February, 4, 0, 0)}, // Monday to Monday
		{"month", utc(time.February, 1, 0, 0), utc(time.March, 1, 0, 0)},
	}
	for _, tt := range cases {
		start, end := period(t, tt.period).window(at)
		if !start.Equal(tt.start) || !end.Equal(tt.end) {
			t.Errorf("%s: %s to %s, want %s to %s", tt.period, start, end, tt.start, tt.end)
		}
	}

	for _, bad := range []string{"", "30s", "0", "-1h", "daily", "1"} {
		if _, err := ParsePeriod(bad); err == nil {
			t.Errorf("ParsePeriod(%q) was accepted", bad)
		}
	}
}

func TestBudgetConfigIsChecked(t *testing.T) {
	good := `"limit_usd": 1, "period": "1h", "action": "warn"`
	cases := map[string]string{
		"no target":             `{` + good + `}`,
		"two targets":           `{"key": "a", "team": "t", ` + good + `}`,
		"a team nobody is on":   `{"team": "reserch", ` + good + `}`,
		"a key that is not one": `{"key": "b", ` + good + `}`,
		"no limit":              `{"key": "a", "period": "1h", "action": "warn"}`,
		"no period":             `{"key": "a", "limit_usd": 1, "action": "warn"}`,
		"no action":             `{"key": "a", "limit_usd": 1, "period": "1h"}`,
		"an unknown action":     `{"key": "a", "limit_usd": 1, "period": "1h", "action": "block"}`,
		"warn_at as a percent":  `{"key": "a", "warn_at": 80, ` + good + `}`,
		"the same budget twice": `{"key": "a", ` + good + `}, {"key": "a", ` + good + `}`,
	}
	keys := `"keys": [{"name": "a", "team": "t", "sha256": "` + hashOf("x") + `"}]`
	for name, budgets := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(`{`+keys+`, "budgets": [`+budgets+`]}`, nil); err == nil {
				t.Error("accepted")
			}
		})
	}

	// Two periods on one target, and a budget on callers without a key.
	b, err := Load(`{`+keys+`, "budgets": [{"key": "a", `+good+`},
		{"key": "a", "limit_usd": 5, "period": "month", "action": "reject"},
		{"team": "anonymous", `+good+`}]}`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(b.Budgets()); got != 3 || !b.Rejects() {
		t.Errorf("%d budgets, rejects = %v; want 3 and true", got, b.Rejects())
	}
}
