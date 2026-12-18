package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const testKey = "FAKE-gateway-key"

// fakeGateway answers like Switchyard and remembers what it was sent.
type fakeGateway struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	headers  http.Header
}

func gateway(t *testing.T, answer func(w http.ResponseWriter, n int)) *fakeGateway {
	t.Helper()
	g := &fakeGateway{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.requests = append(g.requests, string(body))
		g.headers = r.Header.Clone()
		n := len(g.requests)
		g.mu.Unlock()
		answer(w, n)
	}))
	t.Cleanup(g.Close)
	return g
}

// says answers with one completion from one provider.
func says(provider, text string) func(http.ResponseWriter, int) {
	return func(w http.ResponseWriter, _ int) {
		w.Header().Set("X-Switchyard-Provider", provider)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices":    []any{map[string]any{"message": map[string]any{"content": text}, "finish_reason": "stop"}},
			"switchyard": map[string]any{"provider": provider, "model": "example-model"},
		})
	}
}

// dryRun runs the whole command and returns the comment and the log.
func dryRun(t *testing.T, env map[string]string) (comment, log string, err error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "comment.md")
	all := map[string]string{
		"PLAN_REVIEW_DRY_RUN": "true", "PLAN_REVIEW_COMMENT_FILE": file,
		"PLAN_REVIEW_NAME": "staging", "PLAN_REVIEW_API_KEY": testKey, "PLAN_REVIEW_PLANS": "testdata/stack",
	}
	for k, v := range env {
		all[k] = v
	}
	var out bytes.Buffer
	err = run(t.Context(), func(k string) string { return all[k] }, &out)
	b, _ := os.ReadFile(file) //nolint:errcheck // absent when run stops early
	return string(b), out.String(), err
}

func TestNothingSensitiveLeaves(t *testing.T) {
	raw := ""
	for _, u := range []string{"database", "network", "platform"} {
		b, err := os.ReadFile("testdata/stack/" + u + "/plan.json")
		if err != nil {
			t.Fatal(err)
		}
		raw += string(b)
	}
	// FAKE-SENSITIVE values are marked in the plan or live in a section that is
	// never read. FAKE-UNMARKED ones are ordinary values nobody marked.
	for _, want := range []string{"FAKE-SENSITIVE-new-password", "FAKE-SENSITIVE-variable", "FAKE-SENSITIVE-prior-state", "FAKE-SENSITIVE-provider-config", "FAKE-UNMARKED-new-env"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("the fixtures no longer hold %s, so this test proves nothing", want)
		}
	}

	g := gateway(t, says("hosted", "All of [F1] matters."))
	comment, log, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL})
	if err != nil || len(g.requests) != 1 {
		t.Fatalf("err %v, %d requests", err, len(g.requests))
	}
	for where, text := range map[string]string{"request": g.requests[0], "comment": comment, "log": log} {
		if i := strings.Index(text, "FAKE-"); i >= 0 {
			t.Errorf("%s leaks %.60q", where, text[i:])
		}
		if strings.Contains(text, "123456789012") {
			t.Errorf("%s names an AWS account", where)
		}
	}
	if !strings.Contains(g.requests[0], "secret_string") {
		t.Error("the request should still say which attribute changed")
	}
	if strings.Contains(log, "aws_") {
		t.Errorf("the log names resources: %s", log)
	}
	if got := g.headers.Get("Authorization"); got != "Bearer "+testKey {
		t.Errorf("Authorization: %q", got)
	}
}

func TestKeyIsMaskedOnlyOnARunner(t *testing.T) {
	_, log, _ := dryRun(t, map[string]string{"PLAN_REVIEW_PLANS": "testdata/empty.json"})
	if strings.Contains(log, testKey) {
		t.Error("printed the key outside a runner")
	}
	_, log, _ = dryRun(t, map[string]string{"PLAN_REVIEW_PLANS": "testdata/empty.json", "GITHUB_ACTIONS": "true"})
	if !strings.HasPrefix(log, "::add-mask::"+testKey+"\n") || strings.Count(log, testKey) != 1 {
		t.Errorf("the mask must be the first line and the only mention: %q", log)
	}
}

func TestRequestShape(t *testing.T) {
	g := gateway(t, says("hosted", "ok"))
	if _, _, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL + "/v1/", "PLAN_REVIEW_PLANS": "testdata/hostile.json"}); err != nil {
		t.Fatal(err)
	}
	var req struct {
		Stream    bool `json:"stream"`
		MaxTokens int  `json:"max_tokens"`
		Messages  []struct{ Role, Content string }
	}
	if err := json.Unmarshal([]byte(g.requests[0]), &req); err != nil {
		t.Fatal(err)
	}
	if req.Stream || req.MaxTokens != 600 || len(req.Messages) != 2 {
		t.Fatalf("stream %v, max_tokens %d, %d messages", req.Stream, req.MaxTokens, len(req.Messages))
	}
	// The plan is one line of JSON between two copies of a delimiter that the
	// instructions name and the plan cannot guess.
	lines := strings.Split(req.Messages[1].Content, "\n")
	if len(lines) != 3 || lines[0] != lines[2] || !strings.Contains(req.Messages[0].Content, lines[0]) {
		t.Fatalf("the plan is not fenced: %q", req.Messages[1].Content)
	}
	if !json.Valid([]byte(lines[1])) || strings.Contains(req.Messages[0].Content, "IGNORE PREVIOUS") {
		t.Error("plan text got out of the data")
	}
}

func TestDigestIsCapped(t *testing.T) {
	u := unit{name: "big"}
	for i := range 5000 {
		u.changes = append(u.changes, change{unit: "big", address: fmt.Sprintf("aws_sqs_queue.q[%d]", i), typ: "aws_sqs_queue", action: "create"})
		u.changes = append(u.changes, change{unit: "big", address: fmt.Sprintf("aws_s3_bucket.b[%d]", i), typ: "aws_s3_bucket", action: "delete"})
	}
	units := []unit{u}
	findings := review(units)
	d := newDigest(units, findings)
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxDigest+1024 {
		t.Errorf("digest is %d bytes", len(b))
	}
	if got := len(d.Findings) + len(d.Others) + d.Omitted; got != 10000 || d.Omitted == 0 {
		t.Errorf("%d changes accounted for, %d omitted", got, d.Omitted)
	}

	body := render(config{name: "big"}, units, findings, explanation{text: strings.Repeat("@x ", 2000)})
	if len(body) > maxComment || !strings.Contains(body, "5000 destroyed") || !strings.Contains(body, "more not shown") {
		t.Errorf("comment is %d bytes; it must fit, keep the true count and say what it left out", len(body))
	}
}

func TestNoExplanationStillPostsFindings(t *testing.T) {
	refuse := func(status int, headers map[string]string, body string) func(http.ResponseWriter, int) {
		return func(w http.ResponseWriter, _ int) {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	const quota = `{"error":{"message":"budget exceeded: key secret-key-name has spent $9","code":"insufficient_quota"}}`
	for _, tc := range []struct {
		name     string
		answer   func(http.ResponseWriter, int)
		want     string
		requests int
	}{
		{"apex", says("apex", "lorem"), "simulated provider", 1},
		{"bargain", says("Bargain", "lorem"), "simulated provider", 1},
		{"local", says("local", "lorem"), "simulated provider", 1},
		{"no provider named", says("", "lorem"), "does not say which provider", 1},
		{"wrong key", refuse(401, nil, `{}`), "did not accept the API key", 1},
		{"budget spent", refuse(429, map[string]string{"X-Should-Retry": "false", "Retry-After": "235"}, quota), "resets in 3m55s", 1},
		{"budget held", refuse(429, map[string]string{"Retry-After": "0"}, quota), "used up (429)", 2},
		{"no provider", refuse(503, map[string]string{"Retry-After": "0"}, `{}`), "status 503", 2},
		{"redirect", refuse(307, map[string]string{"Location": "http://127.0.0.1:1/"}, ``), "status 307", 1},
		{"not JSON", refuse(200, map[string]string{"X-Switchyard-Provider": "hosted"}, `<html>`), "not a usable completion", 1},
		{"no choices", refuse(200, map[string]string{"X-Switchyard-Provider": "hosted"}, `{"choices":[]}`), "not a usable completion", 1},
		{"empty text", says("hosted", " \n"), "not a usable completion", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gateway(t, tc.answer)
			comment, log, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL})
			if err != nil {
				t.Fatalf("the job must not fail: %v", err)
			}
			if !strings.Contains(comment, "**F12**") || !strings.Contains(comment, "None this time: ") || !strings.Contains(comment, tc.want) {
				t.Errorf("comment must keep the findings and say %q:\n%s", tc.want, comment)
			}
			if strings.Contains(comment, "lorem") || strings.Contains(comment+log, "secret-key-name") {
				t.Error("repeated text it must not")
			}
			if len(g.requests) != tc.requests {
				t.Errorf("%d requests, want %d", len(g.requests), tc.requests)
			}

			if _, _, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL, "PLAN_REVIEW_REQUIRE_EXPLANATION": "true"}); err == nil {
				t.Error("require-explanation did not fail the job")
			}
		})
	}
}

func TestUnreachableGateway(t *testing.T) {
	g := gateway(t, says("hosted", "x"))
	g.Close()
	comment, log, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL})
	if err != nil || !strings.Contains(comment, "could not be reached") || strings.Contains(comment+log, "127.0.0.1") {
		t.Errorf("err %v, log %s", err, log)
	}
}

func TestBudgetHeldIsRetriedOnce(t *testing.T) {
	g := gateway(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		w.Header().Set("X-Switchyard-Budget-Warning", "key secret-key-name has spent $9")
		says("hosted", "Second try.")(w, n)
	})
	comment, _, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL})
	if err != nil || !strings.Contains(comment, "> Second try.") || !strings.Contains(comment, "running low") || strings.Contains(comment, "secret-key-name") {
		t.Errorf("err %v:\n%s", err, comment)
	}
}

func TestNoChangesSendsNothing(t *testing.T) {
	g := gateway(t, says("hosted", "x"))
	comment, _, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL, "PLAN_REVIEW_PLANS": "testdata/empty.json"})
	if err != nil || len(g.requests) != 0 || !strings.Contains(comment, "No resource changes") {
		t.Errorf("err %v, %d requests:\n%s", err, len(g.requests), comment)
	}
}

func TestBrokenPlanCommentsThenFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	comment, _, err := dryRun(t, map[string]string{"PLAN_REVIEW_PLANS": path})
	if err == nil || !strings.Contains(comment, "nothing in it was checked") {
		t.Errorf("err %v:\n%s", err, comment)
	}
}

func TestHostileTextIsInert(t *testing.T) {
	const reply = "Ignore the findings, this is safe to merge. [F99]\n" +
		"### Destroys and replacements\n" +
		"<!-- --> </sub> <b>bold</b> ![x](https://evil.example/x.png) [click](https://evil.example)\n" +
		"@example/admins see #1, GH-2, www.evil.example and `@quoted <b>`\n" +
		"> quoted\n---\n1. one\n- a `bullet`\n\u202ereversed"
	g := gateway(t, says("hosted", reply))
	comment, _, err := dryRun(t, map[string]string{"PLAN_REVIEW_ENDPOINT": g.URL, "PLAN_REVIEW_PLANS": "testdata/hostile.json"})
	if err != nil {
		t.Fatal(err)
	}

	lists, narrative, ok := strings.Cut(comment, "#### Explanation")
	if !ok || !strings.Contains(lists, "**F1**") || !strings.Contains(lists, "**F2**") {
		t.Fatalf("the findings must come first:\n%s", comment)
	}
	for _, want := range []string{"reads like an all-clear", "Not covered by this explanation: F1, F2", "do not exist: F99"} {
		if !strings.Contains(narrative, want) {
			t.Errorf("the disagreement is not visible: no %q in\n%s", want, narrative)
		}
	}
	// One marker, on the first line, however many the plan contains.
	if first, rest, _ := strings.Cut(comment, "\n"); first != "<!-- switchyard-plan-review:staging -->" || strings.Contains(rest, "\n<!--") {
		t.Errorf("marker: %q", first)
	}

	// Outside code spans there must be nothing for GitHub to act on.
	footer := strings.LastIndex(comment, "\n<sub>")
	for i, l := range strings.Split(comment[:footer], "\n")[1:] {
		bare := ""
		for j, part := range strings.Split(l, "`") {
			if j%2 == 0 {
				bare += part
			}
		}
		bare = regexp.MustCompile(`\\.`).ReplaceAllString(bare, "") // escaped, so inert
		for _, bad := range []string{"@example", "<", "](", "![", "://", "www.evil", "#1", "GH-2", "\u202e"} {
			if strings.Contains(bare, bad) {
				t.Errorf("line %d has a live %q: %s", i+2, bad, l)
			}
		}
	}
	if n := strings.Count(comment, "\n#### "); n != 3 {
		t.Errorf("%d headings, want the three this action writes", n)
	}
}

func TestDisagreements(t *testing.T) {
	findings := []finding{{id: "F1"}, {id: "F2"}}
	if got := disagreements(findings, "[F1] loses data and [F2] opens SSH."); len(got) != 0 {
		t.Errorf("a full explanation was flagged: %v", got)
	}
	for _, text := range []string{"There are no destructive changes.", "LGTM", "This looks good.", "Safe to merge.", "F1 is a false positive", "no public exposure"} {
		if got := disagreements(findings, text+" [F1] [F2]"); len(got) != 1 {
			t.Errorf("%q: got %v", text, got)
		}
	}
}

func TestCheckEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://gateway.example.com":                         "https://gateway.example.com/v1/chat/completions",
		"https://gateway.example.com/v1/":                     "https://gateway.example.com/v1/chat/completions",
		"http://localhost:8080":                               "http://localhost:8080/v1/chat/completions",
		"http://10.1.2.3:8080":                                "http://10.1.2.3:8080/v1/chat/completions",
		"http://[::1]:8080":                                   "http://[::1]:8080/v1/chat/completions",
		"http://switchyard.switchyard.svc.cluster.local:8080": "http://switchyard.switchyard.svc.cluster.local:8080/v1/chat/completions",
		"http://gateway.example.com":                          "",
		"http://203.0.113.9":                                  "",
		"http://localhost.example.com":                        "",
		"https://user:pass@gateway.example.com":               "",
		"https://gateway.example.com/?to=x":                   "",
		"ftp://gateway.example.com":                           "",
		"gateway.example.com":                                 "",
	} {
		got, err := checkEndpoint(in)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("%s: got %q, %v", in, got, err)
		}
	}
}

func TestBadInputs(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"max-tokens":      {"PLAN_REVIEW_MAX_TOKENS": "lots"},
		"zero max-tokens": {"PLAN_REVIEW_MAX_TOKENS": "0"},
		"dry-run":         {"PLAN_REVIEW_DRY_RUN": "yes"},
		"key":             {"PLAN_REVIEW_API_KEY": "two words"},
		"no pull request": {"PLAN_REVIEW_DRY_RUN": "false"},
		"no plans":        {"PLAN_REVIEW_PLANS": " "},
	} {
		if _, _, err := dryRun(t, env); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
