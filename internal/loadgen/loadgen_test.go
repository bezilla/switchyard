package loadgen

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bezilla/switchyard/internal/accounts"
	"github.com/bezilla/switchyard/internal/breaker"
	"github.com/bezilla/switchyard/internal/provider"
	"github.com/bezilla/switchyard/internal/router"
	"github.com/bezilla/switchyard/internal/telemetry"
)

func newGenerator(t *testing.T, spec string) (*Generator, *accounts.Book) {
	t.Helper()
	tel, err := telemetry.New(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	book, err := accounts.Load(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	// One token a reply at a dollar a token, and fast.
	sim := provider.New(provider.Config{
		Name: "p", Model: "m", MinReplyTokens: 1, MaxReplyTokens: 1,
		Rates: provider.Rates{CompletionUSDPerMTok: 1_000_000},
		TTFT:  provider.Latency{Floor: time.Microsecond}, PerToken: provider.Latency{Floor: time.Microsecond},
	})
	r := router.New(router.PolicyFailover, nil, &router.Target{Provider: sim, Breaker: breaker.New(breaker.DefaultConfig())})
	return New(r, tel, book, slog.New(slog.NewTextHandler(io.Discard, nil)), Config{Seed: 1}), book
}

func TestTrafficIsSplitByShare(t *testing.T) {
	g, _ := newGenerator(t, `{
		"keys": [{"name": "a", "team": "a", "sha256": "00000000000000000000000000000000000000000000000000000000000000aa"}],
		"synthetic": [{"name": "a", "share": 5}, {"name": "b", "share": 1}]}`)

	const draws = 6000
	got := map[string]int{}
	for range draws {
		got[g.pick().Key]++
	}
	a, b := got["loadgen-a"], got["loadgen-b"]
	if a < 4800 || a > 5200 || b < 800 || b > 1200 || a+b != draws {
		t.Errorf("%d draws split %v, want about 5000 loadgen-a, 1000 loadgen-b, and nothing as the real key a", draws, got)
	}

	g, _ = newGenerator(t, "")
	if who := g.pick(); who != accounts.Loadgen {
		t.Errorf("with no shares the traffic is %+v, want loadgen", who)
	}
}

func TestSyntheticTrafficSpendsItsBudget(t *testing.T) {
	g, book := newGenerator(t, `{"budgets": [{"team": "loadgen", "limit_usd": 3, "period": "month", "action": "reject"}]}`)
	for range 10 {
		g.one(context.Background())
	}
	if got := book.Budgets()[0]; got.SpentUSD != 3 || got.ReservedUSD != 0 {
		t.Errorf("ten requests at $1 against $3: %+v, want exactly $3 spent and nothing reserved", got)
	}
}

// Zero has to mean zero from the first moment. It used to become the default
// rate, and only turning the traffic off after startup worked.
func TestZeroRateSendsNothingUntilItIsRaised(t *testing.T) {
	// A dollar a request, so the budget is a count of requests.
	g, book := newGenerator(t, `{"budgets": [{"team": "loadgen", "limit_usd": 1e9, "period": "month", "action": "warn"}]}`)
	requests := func() float64 { return book.Budgets()[0].SpentUSD }

	if got := g.Rate(); got != 0 {
		t.Fatalf("a generator configured at 0 starts at %v rps", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// Long enough for a dozen requests at the rate zero used to become.
	time.Sleep(time.Second)
	if got := requests(); got != 0 {
		t.Fatalf("%v requests at 0 rps", got)
	}

	g.SetRate(500)
	for deadline := time.Now().Add(5 * time.Second); requests() < 20; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%v requests five seconds after raising the rate to 500 rps", requests())
		}
	}
}
