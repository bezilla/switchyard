package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/bezilla/switchyard/internal/provider"
)

// Obviously not a secret, and distinctive enough to search for.
const testKey = "not-a-secret-test-key-0001"

// testAccounts is one key on one team with a reject budget of a dollar, warned
// about from half way.
func testAccounts(requireKey bool) string {
	sum := sha256.Sum256([]byte(testKey))
	return fmt.Sprintf(`{"require_key": %v,
		"keys": [{"name": "ci", "team": "platform", "sha256": "%s"}],
		"budgets": [{"key": "ci", "limit_usd": 1, "warn_at": 0.5, "period": "24h", "action": "reject"}]}`,
		requireKey, hex.EncodeToString(sum[:]))
}

// meteredProvider serves a fixed number of one-token chunks at a fixed price
// and then ends however the test says.
type meteredProvider struct {
	rates  provider.Rates
	chunks int
	err    error  // what Next returns at the end; nil means io.EOF
	onLast func() // called before the last Next

	mu     sync.Mutex
	starts int
}

func (p *meteredProvider) Name() string                { return "metered" }
func (p *meteredProvider) Model() string               { return "metered-1" }
func (p *meteredProvider) Rates() provider.Rates       { return p.rates }
func (p *meteredProvider) Probe(context.Context) error { return nil }

func (p *meteredProvider) Start(context.Context, provider.Request) (provider.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	return &meteredStream{p: p}, nil
}

type meteredStream struct {
	p       *meteredProvider
	emitted int
}

func (s *meteredStream) Next(ctx context.Context) (provider.Chunk, error) {
	if s.emitted == s.p.chunks {
		if s.p.onLast != nil {
			s.p.onLast()
		}
		if err := ctx.Err(); err != nil {
			return provider.Chunk{}, err
		}
		if s.p.err != nil {
			return provider.Chunk{}, s.p.err
		}
		return provider.Chunk{}, io.EOF
	}
	s.emitted++
	return provider.Chunk{Text: "x", Index: s.emitted - 1}, nil
}

func (s *meteredStream) Usage() provider.Usage { return s.p.rates.Usage(10, s.emitted) }
func (s *meteredStream) Close() error          { return nil }

// tenCents costs $0.02 for its ten prompt tokens and a cent for each of eight
// completion tokens: ten cents a request.
func tenCents() *meteredProvider {
	return &meteredProvider{
		rates:  provider.Rates{PromptUSDPerMTok: 2_000, CompletionUSDPerMTok: 10_000},
		chunks: 8,
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The same question in each endpoint's language.
var endpoints = []struct{ path, body string }{
	{"/v1/chat", `{"prompt": "hello", "max_tokens": 8}`},
	{"/v1/chat/completions", `{"messages": [{"role": "user", "content": "hello"}], "max_tokens": 8}`},
}

func call(ctx context.Context, h http.Handler, method, path, body, key string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	h.ServeHTTP(rec, req)
	return rec
}

func scrape(h http.Handler) string {
	return call(context.Background(), h, http.MethodGet, "/metrics", "", "").Body.String()
}

// metric sums the series of one metric whose labels include every one given,
// and reports how many there were.
func metric(t *testing.T, h http.Handler, name string, labels ...string) (sum float64, series int) {
	t.Helper()
next:
	for _, line := range strings.Split(scrape(h), "\n") {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		for _, l := range labels {
			if !strings.Contains(line, l) {
				continue next
			}
		}
		v, err := strconv.ParseFloat(line[strings.LastIndex(line, " ")+1:], 64)
		if err != nil {
			t.Fatalf("parse %q: %v", line, err)
		}
		sum += v
		series++
	}
	return sum, series
}

func TestSpendIsAttributed(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.path, func(t *testing.T) {
			h := newAccountServer(t, testAccounts(false), io.Discard, tenCents())

			for _, key := range []string{testKey, testKey, "", "a-key-nobody-configured"} {
				if rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, key); rec.Code != http.StatusOK {
					t.Fatalf("status = %d: %s", rec.Code, rec.Body)
				}
			}

			model := `model="metered-1",`
			for _, tt := range []struct {
				team, key          string
				usd, prompt, reply float64
			}{
				{"platform", "ci", 0.20, 20, 16},
				{"anonymous", "anonymous", 0.10, 10, 8},
				{"unknown", "unknown", 0.10, 10, 8},
			} {
				who := []string{model, `provider="metered"`, `team="` + tt.team + `"`, `key_name="` + tt.key + `"`}
				if got, n := metric(t, h, "switchyard_cost_usd_total", who...); !near(got, tt.usd) || n != 1 {
					t.Errorf("%s spent $%v in %d series, want $%v in one", tt.team, got, n, tt.usd)
				}
				if got, _ := metric(t, h, "switchyard_tokens_total", append(who, `kind="prompt"`)...); got != tt.prompt {
					t.Errorf("%s prompt tokens = %v, want %v", tt.team, got, tt.prompt)
				}
				if got, _ := metric(t, h, "switchyard_tokens_total", append(who, `kind="completion"`)...); got != tt.reply {
					t.Errorf("%s completion tokens = %v, want %v", tt.team, got, tt.reply)
				}
			}
			if got, _ := metric(t, h, "switchyard_budget_spent_usd", `name="ci"`); !near(got, 0.20) {
				t.Errorf("the budget saw $%v, want $0.20: only this key's requests count", got)
			}
		})
	}
}

func TestBudgetWarnsThenRejects(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.path, func(t *testing.T) {
			p := tenCents()
			var logs bytes.Buffer
			h := newAccountServer(t, testAccounts(false), &logs, p)

			// Ten requests at ten cents fit in a dollar. The sixth is the first
			// to start with half of it gone.
			for i := 1; i <= 10; i++ {
				rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, testKey)
				if rec.Code != http.StatusOK {
					t.Fatalf("request %d: status = %d: %s", i, rec.Code, rec.Body)
				}
				warning := rec.Header().Get("X-Switchyard-Budget-Warning")
				if (warning != "") != (i > 5) {
					t.Errorf("request %d: warning header = %q", i, warning)
				}
				if i == 6 && !strings.Contains(warning, "key ci has spent $0.5000 of its $1.0000 budget") {
					t.Errorf("warning = %q, want it to say who, how much and of what", warning)
				}
			}

			rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, testKey)
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429: %s", rec.Code, rec.Body)
			}
			if secs, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || secs < 1 || secs > 86400 {
				t.Errorf("Retry-After = %q, want seconds until the period ends", rec.Header().Get("Retry-After"))
			}
			if got := rec.Header().Get("X-Should-Retry"); got != "false" {
				t.Errorf("X-Should-Retry = %q, want false", got)
			}
			if got := rec.Header().Get("X-Switchyard-Provider"); got != "" {
				t.Errorf("a refused request names provider %q", got)
			}
			code, msg := refusalBody(t, ep.path, rec.Body.Bytes())
			if code != "insufficient_quota" || !strings.Contains(msg, "budget exceeded: key ci has spent $1.0000") {
				t.Errorf("code = %q, message = %q", code, msg)
			}

			// No provider was asked, and the availability SLO never hears of it:
			// its queries read switchyard_requests_total, and this is not in it.
			if p.starts != 10 {
				t.Errorf("the provider was started %d times, want 10", p.starts)
			}
			if got, _ := metric(t, h, "switchyard_requests_total"); got != 10 {
				t.Errorf("requests_total = %v, want 10: a refusal was counted as a request", got)
			}
			if got, _ := metric(t, h, "switchyard_request_duration_seconds_count"); got != 10 {
				t.Errorf("duration count = %v, want 10: refusals would drag the latency panels down", got)
			}
			if got, _ := metric(t, h, "switchyard_budget_rejections_total", `scope="key"`, `name="ci"`, `period="24h"`); got != 1 {
				t.Errorf("rejections = %v, want 1", got)
			}
			if got, _ := metric(t, h, "switchyard_budget_warnings_total", `name="ci"`); got != 5 {
				t.Errorf("warnings = %v, want 5", got)
			}
			if got := strings.Count(logs.String(), "budget warning"); got != 1 {
				t.Errorf("%d warning log lines for 5 warnings, want 1", got)
			}

			// Somebody else is unaffected.
			if rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, ""); rec.Code != http.StatusOK {
				t.Errorf("an anonymous request got %d", rec.Code)
			}
		})
	}
}

// refusalBody reads a refusal in the shape each endpoint promises.
func refusalBody(t *testing.T, path string, body []byte) (code, msg string) {
	t.Helper()
	if path == "/v1/chat" {
		var out struct{ Error, Code string }
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return out.Code, out.Error
	}
	var out struct {
		Error struct{ Message, Type, Code string }
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if out.Error.Type == "" {
		t.Errorf("no error type in %s", body)
	}
	return out.Error.Code, out.Error.Message
}

func TestRequireKey(t *testing.T) {
	p := tenCents()
	h := newAccountServer(t, testAccounts(true), io.Discard, p)

	for _, ep := range endpoints {
		for _, key := range []string{"", "a-key-nobody-configured"} {
			rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, key)
			code, msg := refusalBody(t, ep.path, rec.Body.Bytes())
			if rec.Code != http.StatusUnauthorized || code != "invalid_api_key" || msg == "" {
				t.Errorf("%s with key %q: %d %q %q, want a 401", ep.path, key, rec.Code, code, msg)
			}
			if rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%s: no WWW-Authenticate challenge", ep.path)
			}
		}
	}
	if p.starts != 0 {
		t.Errorf("the provider was started %d times by callers without a key", p.starts)
	}
	for _, reason := range []string{"missing", "unknown"} {
		if got, _ := metric(t, h, "switchyard_auth_rejections_total", `reason="`+reason+`"`); got != 2 {
			t.Errorf("%s rejections = %v, want 2", reason, got)
		}
	}
	if got, n := metric(t, h, "switchyard_requests_total"); n != 0 {
		t.Errorf("requests_total = %v, want nothing recorded", got)
	}

	if rec := call(context.Background(), h, http.MethodGet, "/v1/models", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /v1/models without a key = %d, want 401", rec.Code)
	}
	if rec := call(context.Background(), h, http.MethodGet, "/v1/models", "", testKey); rec.Code != http.StatusOK {
		t.Errorf("GET /v1/models with a key = %d, want 200", rec.Code)
	}
	for _, ep := range endpoints {
		if rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, testKey); rec.Code != http.StatusOK {
			t.Errorf("%s with the key = %d, want 200", ep.path, rec.Code)
		}
	}
}

// A completion nobody received was still generated. Three tokens and the prompt
// are five cents, whoever hung up.
func TestUnfinishedStreamsStillCost(t *testing.T) {
	for _, ep := range endpoints {
		for _, who := range []string{"caller", "provider"} {
			t.Run(ep.path+" ended by the "+who, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				p := tenCents()
				p.chunks = 3
				outcome := "stream_error"
				if who == "caller" {
					p.onLast, outcome = cancel, "canceled"
				} else {
					p.err = errors.New("connection reset")
				}
				h := newAccountServer(t, testAccounts(false), io.Discard, p)

				call(ctx, h, http.MethodPost, ep.path, ep.body, testKey)

				if got, _ := metric(t, h, "switchyard_requests_total", `outcome="`+outcome+`"`); got != 1 {
					t.Errorf("%s = %v, want 1", outcome, got)
				}
				if got, _ := metric(t, h, "switchyard_cost_usd_total", `team="platform"`); !near(got, 0.05) {
					t.Errorf("cost = $%v, want $0.05", got)
				}
				if got, _ := metric(t, h, "switchyard_budget_spent_usd"); !near(got, 0.05) {
					t.Errorf("budget spent = $%v, want $0.05", got)
				}
				if got, _ := metric(t, h, "switchyard_budget_reserved_usd"); got != 0 {
					t.Errorf("$%v is still reserved for a request that is over", got)
				}
			})
		}
	}
}

// When nobody serves the request nothing was spent, and nothing stays held.
func TestUnservedRequestReleasesItsHold(t *testing.T) {
	starts := 0
	h := newAccountServer(t, testAccounts(false), io.Discard,
		&fakeProvider{name: "down", kind: provider.KindUnavailable, starts: &starts}, &neverServes{tenCents()})
	for _, ep := range endpoints {
		if rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, testKey); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	}
	spent, _ := metric(t, h, "switchyard_budget_spent_usd")
	reserved, _ := metric(t, h, "switchyard_budget_reserved_usd")
	if spent != 0 || reserved != 0 {
		t.Errorf("spent $%v and reserved $%v, want nothing", spent, reserved)
	}
}

// neverServes has a price, so requests reserve something, and no capacity.
type neverServes struct{ *meteredProvider }

func (neverServes) Start(context.Context, provider.Request) (provider.Stream, error) {
	return nil, &provider.Failure{Provider: "metered", Kind: provider.KindCapacity, Message: "full"}
}

func TestUnpricedIsReportedAsUnknown(t *testing.T) {
	p := tenCents()
	p.rates = provider.Rates{Unpriced: true}
	h := newAccountServer(t, "", io.Discard, p)

	done := lastDoneEvent(t, call(context.Background(), h, http.MethodPost, endpoints[0].path, endpoints[0].body, "").Body.String())
	if v, present := done["estimated_cost_usd"]; !present || v != nil {
		t.Errorf("done event cost = %v (present: %v), want null", v, present)
	}
	if done["completion_tokens"] != 8.0 {
		t.Errorf("completion tokens = %v, want 8: an unknown price is not an unknown size", done["completion_tokens"])
	}
	out := decodeOpenAI(t, call(context.Background(), h, http.MethodPost, endpoints[1].path, endpoints[1].body, ""))
	if out.Switchyard.CostUSD != nil || out.Switchyard.Model != "metered-1" {
		t.Errorf("switchyard = %+v, want a null cost from metered-1", out.Switchyard)
	}

	if got, _ := metric(t, h, "switchyard_unpriced_requests_total", `model="metered-1"`); got != 2 {
		t.Errorf("unpriced requests = %v, want 2", got)
	}
	if _, n := metric(t, h, "switchyard_cost_usd_total"); n != 0 {
		t.Errorf("%d cost series for a model with no price, want none", n)
	}
	if got, _ := metric(t, h, "switchyard_tokens_total"); got != 36 {
		t.Errorf("tokens = %v, want 36", got)
	}

	// Free is different: a series, at zero.
	free := tenCents()
	free.rates = provider.Rates{}
	h = newAccountServer(t, "", io.Discard, free)
	out = decodeOpenAI(t, call(context.Background(), h, http.MethodPost, endpoints[1].path, endpoints[1].body, ""))
	if got, n := metric(t, h, "switchyard_cost_usd_total"); got != 0 || n != 1 || out.Switchyard.CostUSD != 0.0 {
		t.Errorf("free model: $%v in %d series, response %v; want $0 in one", got, n, out.Switchyard.CostUSD)
	}
}

// The caller's key is for the gateway. It must not reach a provider, a metric, a
// log line, a response or the admin snapshot, whether it was recognized or not.
func TestGatewayKeyGoesNowhere(t *testing.T) {
	const strangerKey = "not-a-secret-stranger-0002"
	var (
		mu   sync.Mutex
		sent bytes.Buffer
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = r.Header.Write(&sent)
		sent.Write(body)
		mu.Unlock()
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	up, err := provider.NewUpstream(provider.UpstreamConfig{Name: "up", BaseURL: srv.URL, Model: "m"},
		"not-a-secret-upstream-0003", provider.Rates{CompletionUSDPerMTok: 600_000})
	if err != nil {
		t.Fatal(err)
	}

	var logs, seen bytes.Buffer
	for _, requireKey := range []bool{false, true} {
		h := newAccountServer(t, testAccounts(requireKey), &logs, up)
		for _, key := range []string{testKey, strangerKey} {
			for _, ep := range endpoints {
				// Three times each, to get through the warning and the refusal.
				for range 3 {
					rec := call(context.Background(), h, http.MethodPost, ep.path, ep.body, key)
					_ = rec.Header().Write(&seen)
					seen.Write(rec.Body.Bytes())
				}
			}
		}
		seen.WriteString(scrape(h))
		seen.Write(call(context.Background(), h, http.MethodGet, "/admin/state", "", "").Body.Bytes())
	}

	// The test is worthless if the paths it means to cover were not taken.
	for _, want := range []string{"budget exceeded", "Budget-Warning", "invalid_api_key", `team="platform"`, `"budgets"`} {
		if !strings.Contains(seen.String(), want) {
			t.Errorf("nothing produced %q", want)
		}
	}
	if !strings.Contains(sent.String(), "not-a-secret-upstream-0003") {
		t.Error("the upstream was not sent its own credential")
	}

	sum := sha256.Sum256([]byte(testKey))
	for where, text := range map[string]string{"upstream": sent.String(), "logs": logs.String(), "responses and metrics": seen.String()} {
		for _, secret := range []string{testKey, strangerKey, hex.EncodeToString(sum[:])} {
			if strings.Contains(text, secret) {
				t.Errorf("%s in the %s", secret, where)
			}
		}
	}
}
