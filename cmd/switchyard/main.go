// Command switchyard runs the AI provider gateway: three simulated providers, a
// router that fails over between them, a load generator that keeps traffic
// moving, and a Prometheus endpoint that makes all of it visible.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/bezilla/switchyard/internal/accounts"
	"github.com/bezilla/switchyard/internal/breaker"
	"github.com/bezilla/switchyard/internal/loadgen"
	"github.com/bezilla/switchyard/internal/provider"
	"github.com/bezilla/switchyard/internal/router"
	"github.com/bezilla/switchyard/internal/server"
	"github.com/bezilla/switchyard/internal/telemetry"
)

// version is stamped at build time via -ldflags.
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "switchyard: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr         = flag.String("addr", envString("SWITCHYARD_ADDR", ":8080"), "listen address")
		policyFlag   = flag.String("policy", envString("SWITCHYARD_POLICY", "failover"), "routing policy: failover or cost")
		rps          = flag.Float64("rps", envFloat("SWITCHYARD_RPS", 12), "load generator requests per second, 0 to disable")
		seed         = flag.Uint64("seed", envUint("SWITCHYARD_SEED", 1), "simulation seed")
		probeEvery   = flag.Duration("probe-interval", envDuration("SWITCHYARD_PROBE_INTERVAL", time.Second), "health probe interval")
		probeTimeout = flag.Duration("probe-timeout", envDuration("SWITCHYARD_PROBE_TIMEOUT", 2*time.Second), "health probe timeout")
		earlyRecover = flag.Bool("probe-early-recovery", envBool("SWITCHYARD_PROBE_EARLY_RECOVERY", false),
			"let two passing health probes cut an open circuit's cooldown short (demo affordance; see DESIGN.md)")
		upstreams = flag.String("upstreams", envString("SWITCHYARD_UPSTREAMS", ""),
			"OpenAI-compatible upstreams as JSON, or @path to a file holding it; empty means simulated providers only")
		pricing = flag.String("pricing", envString("SWITCHYARD_PRICING", ""),
			"prices per provider and model as JSON, or @path to a file holding it; layered over the built-in table")
		accountsFlag = flag.String("accounts", envString("SWITCHYARD_ACCOUNTS", ""),
			"gateway keys, teams and budgets as JSON, or @path to a file holding it; empty means everybody is anonymous")
		reqTimeout = flag.Duration("request-timeout", envDuration("SWITCHYARD_REQUEST_TIMEOUT", 30*time.Second),
			"how long one synthetic request may take before the load generator gives up on it")
	)
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	policy := router.Policy(*policyFlag)
	if !policy.Valid() {
		return fmt.Errorf("unknown policy %q: want failover or cost", *policyFlag)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tel, err := telemetry.New(ctx, version)
	if err != nil {
		return fmt.Errorf("start telemetry: %w", err)
	}
	defer func() {
		if err := tel.Shutdown(context.Background()); err != nil {
			log.Error("telemetry shutdown", "error", err)
		}
	}()

	// Priority is the failover order: apex first because it is the fastest and
	// most reliable, local last because it is the smallest. Cost routing
	// ignores this ordering entirely and uses it only to break ties.
	breakerCfg := breaker.DefaultConfig()
	breakerCfg.ProbeEarlyRecovery = *earlyRecover

	prices, err := provider.LoadPrices(*pricing)
	if err != nil {
		return err
	}

	targets := []*router.Target{
		{Provider: provider.Apex(*seed, prices), Priority: 10, Breaker: breaker.New(breakerCfg)},
		{Provider: provider.Bargain(*seed, prices), Priority: 20, Breaker: breaker.New(breakerCfg)},
		{Provider: provider.Local(*seed, prices), Priority: 30, Breaker: breaker.New(breakerCfg)},
	}

	// Real upstreams are added to the same target list, with the same breaker
	// configuration, behind the same router. Nothing downstream of here knows
	// which providers do network I/O -- that is the point of the exercise, and
	// it is also the only way the failover behavior demonstrated on simulated
	// providers is evidence about anything else.
	//
	// The simulated three are never removed. Reproducible failure injection is
	// what makes the failover claim checkable, and you cannot reproducibly
	// break somebody else's service.
	upstreamCfgs, err := provider.LoadUpstreams(*upstreams)
	if err != nil {
		return err
	}
	built, err := provider.BuildUpstreams(upstreamCfgs, []string{"apex", "bargain", "local"}, prices)
	if err != nil {
		return err
	}
	for i, up := range built {
		targets = append(targets, &router.Target{
			Provider: up,
			Priority: upstreamCfgs[i].Priority,
			Breaker:  breaker.New(breakerCfg),
		})
		log.Info("upstream configured",
			"provider", up.Name(),
			"base_url", upstreamCfgs[i].BaseURL,
			"model", up.Model(),
			"priority", upstreamCfgs[i].Priority,
			"max_concurrent", up.Capacity())
	}

	book, err := accounts.Load(*accountsFlag, tel.BudgetObserver(log))
	if err != nil {
		return err
	}

	if err := checkPrices(targets, book, log); err != nil {
		return err
	}

	rt := router.New(policy, tel.Observer(), targets...)
	if err := tel.RegisterGauges(rt); err != nil {
		return fmt.Errorf("register gauges: %w", err)
	}
	if err := tel.RegisterBudgets(book); err != nil {
		return fmt.Errorf("register budget gauges: %w", err)
	}
	if book.Rejects() && !book.RequireKey() {
		// True of the demo, and worth knowing anywhere else.
		log.Info("budgets can be avoided by leaving out the key: require_key is off")
	}

	health := router.NewHealthChecker(rt, *probeEvery, *probeTimeout)
	go health.Run(ctx)

	gen := loadgen.New(rt, tel, book, log, loadgen.Config{
		RPS: *rps, Seed: *seed, RequestTimeout: *reqTimeout,
	})
	go gen.Run(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.New(rt, tel, book, gen, log, version).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// No WriteTimeout: responses are server-sent event streams that stay
		// open for as long as the completion takes, and a write deadline would
		// cut the slow provider off mid-answer for looking exactly like the
		// failure it is meant to demonstrate.
	}

	errc := make(chan error, 1)
	go func() {
		log.Info("switchyard listening",
			"addr", *addr, "policy", policy, "rps", *rps, "version", version,
			"probe_early_recovery", *earlyRecover,
			"keys", book.Keys(), "budgets", len(book.Budgets()), "require_key", book.RequireKey())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		log.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("http shutdown: %w", err)
	}
	return nil
}

// checkPrices looks for models nobody has priced. It runs at startup because the
// alternative is finding out from a spend panel that was wrong all month.
//
// Normally that is a warning. It is fatal when keys are required and a budget
// rejects, because that combination is somebody relying on a limit, and a limit
// that cannot see part of the spending is not one. Without require_key the same
// budget can be avoided by leaving the key out, so refusing to start would
// protect nothing and would break pointing the demo at a new upstream.
func checkPrices(targets []*router.Target, book *accounts.Book, log *slog.Logger) error {
	for _, t := range targets {
		if !t.Provider.Rates().Unpriced {
			continue
		}
		model := provider.ModelOf(t.Provider)
		if book.RequireKey() && book.Rejects() {
			return fmt.Errorf("%s/%s has no price, so the budgets that reject could not count it: "+
				"add it to the pricing file (-pricing)", t.Name(), model)
		}
		log.Warn("no price for this model: its cost is reported as unknown, and no budget will count it",
			"provider", t.Name(), "model", model)
	}
	return nil
}

func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envUint(key string, def uint64) uint64 {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.ParseUint(v, 10, 64); err == nil {
			return i
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
