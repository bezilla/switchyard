package telemetry

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/bezilla/switchyard/internal/accounts"
)

// BudgetObserver adapts Telemetry to accounts.Observer. Every warning and
// rejection is counted; only the first of each period is logged, because a
// budget that is gone refuses every request until it resets and the second
// identical line has nothing to add.
func (t *Telemetry) BudgetObserver(log *slog.Logger) accounts.Observer {
	return budgetObserver{t: t, log: log}
}

type budgetObserver struct {
	t   *Telemetry
	log *slog.Logger
}

func (o budgetObserver) Warned(s accounts.Status, c accounts.Caller, first bool) {
	o.t.budgetWarned.Add(context.Background(), 1, budgetAttrs(s))
	if first {
		o.log.Warn("budget warning", budgetFields(s, c)...)
	}
}

func (o budgetObserver) Rejected(s accounts.Status, c accounts.Caller, first bool) {
	o.t.budgetRejected.Add(context.Background(), 1, budgetAttrs(s))
	if first {
		o.log.Warn("budget exceeded, rejecting requests until it resets", budgetFields(s, c)...)
	}
}

func budgetFields(s accounts.Status, c accounts.Caller) []any {
	return []any{
		"scope", s.Scope, "name", s.Name, "period", s.Period,
		"spent_usd", s.SpentUSD, "reserved_usd", s.ReservedUSD, "limit_usd", s.LimitUSD,
		"resets_at", s.ResetsAt, "team", c.Team, "key_name", c.Key,
	}
}

func budgetAttrs(s accounts.Status) metric.MeasurementOption {
	return metric.WithAttributes(budgetLabels(s)...)
}

// budgetLabels identify a budget. They are the same on the gauges and the
// counters, so a dashboard can divide one by the other.
func budgetLabels(s accounts.Status) []attribute.KeyValue {
	return []attribute.KeyValue{
		AttrScope.String(string(s.Scope)), AttrName.String(s.Name), AttrPeriod.String(s.Period),
	}
}

// BudgetSource is what the budget gauges read from each collection.
type BudgetSource interface {
	// Budgets reports every budget as of now.
	Budgets() []accounts.Status
}

// RegisterBudgets installs gauges for what each budget allows and what has been
// spent against it. Read at scrape time, like the breaker state and for the
// same reason: a budget resets on the clock, whether or not a request arrives
// to notice.
func (t *Telemetry) RegisterBudgets(src BudgetSource) error {
	limit, err := t.meter.Float64ObservableGauge("switchyard.budget.limit.usd",
		metric.WithDescription("Configured spending limit per period, in US dollars."))
	if err != nil {
		return err
	}
	spent, err := t.meter.Float64ObservableGauge("switchyard.budget.spent.usd",
		metric.WithDescription("Estimated spend in the current period, in US dollars. Returns to zero when the period turns over or the gateway restarts."))
	if err != nil {
		return err
	}
	reserved, err := t.meter.Float64ObservableGauge("switchyard.budget.reserved.usd",
		metric.WithDescription("Worst-case cost of the requests in flight, held against the budget until they finish."))
	if err != nil {
		return err
	}
	_, err = t.meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for _, s := range src.Budgets() {
			attrs := budgetAttrs(s)
			o.ObserveFloat64(limit, s.LimitUSD, attrs)
			o.ObserveFloat64(spent, s.SpentUSD, attrs)
			o.ObserveFloat64(reserved, s.ReservedUSD, attrs)
		}
		return nil
	}, limit, spent, reserved)
	if err != nil {
		return err
	}

	// Started at zero for the reason given in RegisterGauges.
	ctx := context.Background()
	for _, s := range src.Budgets() {
		t.budgetWarned.Add(ctx, 0, budgetAttrs(s))
		t.budgetRejected.Add(ctx, 0, budgetAttrs(s))
	}
	for _, reason := range []error{accounts.ErrMissingKey, accounts.ErrUnknownKey} {
		t.authRejected.Add(ctx, 0, metric.WithAttributes(AttrReason.String(authReason(reason))))
	}
	return nil
}
