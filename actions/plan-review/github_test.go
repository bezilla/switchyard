package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type fakeComment struct {
	ID   int64             `json:"id"`
	Body string            `json:"body"`
	User map[string]string `json:"user"`
}

// fakeGitHub keeps one pull request's comments. It is the part of the API the
// action uses, with the same paths, paging and status codes.
type fakeGitHub struct {
	*httptest.Server
	me       string
	comments []fakeComment
	writes   []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{me: "github-actions[bot]"}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"data":{"viewer":{"login":%q}}}`, f.me)
	})
	mux.HandleFunc("GET /repos/o/r/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		from := min((page-1)*100, len(f.comments))
		_ = json.NewEncoder(w).Encode(f.comments[from:min(from+100, len(f.comments))])
	})
	body := func(r *http.Request) string {
		var in struct{ Body string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		return in.Body
	}
	mux.HandleFunc("POST /repos/o/r/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		f.add(f.me, body(r))
		f.writes = append(f.writes, "create")
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("PATCH /repos/o/r/issues/comments/{id}", func(_ http.ResponseWriter, r *http.Request) {
		for i := range f.comments {
			if strconv.FormatInt(f.comments[i].ID, 10) == r.PathValue("id") {
				f.comments[i].Body = body(r)
			}
		}
		f.writes = append(f.writes, "update "+r.PathValue("id"))
	})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer FAKE-github-token" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitHub) add(login, body string) {
	f.comments = append(f.comments, fakeComment{ID: int64(len(f.comments) + 1), Body: body, User: map[string]string{"login": login}})
}

func (f *fakeGitHub) run(t *testing.T, name, plans, token string) (string, error) {
	t.Helper()
	env := map[string]string{
		"PLAN_REVIEW_PLANS": plans, "PLAN_REVIEW_NAME": name, "PLAN_REVIEW_PULL_REQUEST": "7", "PLAN_REVIEW_GITHUB_TOKEN": token,
		"GITHUB_REPOSITORY": "o/r", "GITHUB_API_URL": f.URL, "GITHUB_GRAPHQL_URL": f.URL + "/graphql",
	}
	var log bytes.Buffer
	err := run(t.Context(), func(k string) string { return env[k] }, &log)
	return log.String(), err
}

func TestCommentIsUpdatedInPlace(t *testing.T) {
	f := newFakeGitHub(t)
	mark := marker("staging")

	// None of these may be touched: somebody else's comment with the marker, our
	// own comment quoting it further down, and our own for another stack. A full
	// page of other comments means the right one is on page two.
	f.add("someone-else", mark+"\nmine now")
	f.add(f.me, "### Plan\n"+mark)
	f.add(f.me, marker("prod")+"\nprod")
	for range 100 {
		f.add("someone-else", "hello")
	}
	others := fmt.Sprint(f.comments)

	for i, plans := range []string{"testdata/stack", "testdata/quiet.json"} {
		log, err := f.run(t, "staging", plans, "FAKE-github-token")
		if err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, log)
		}
	}
	if got := strings.Join(f.writes, ", "); got != "create, update 104" {
		t.Errorf("writes: %s", got)
	}
	if got := fmt.Sprint(f.comments[:103]); got != others {
		t.Error("a comment that is not ours was changed")
	}
	if last := f.comments[103].Body; !strings.HasPrefix(last, mark+"\n") || !strings.Contains(last, "found no destroys") {
		t.Errorf("the comment is not from the second run:\n%s", last)
	}
}

func TestCommentFailureIsAnError(t *testing.T) {
	f := newFakeGitHub(t)
	_, err := f.run(t, "staging", "testdata/quiet.json", "FAKE-wrong-token")
	if err == nil || !strings.Contains(err.Error(), "pull-requests: write") || len(f.writes) != 0 {
		t.Errorf("got %v", err)
	}
}

func TestMarkerCannotBeClosedEarly(t *testing.T) {
	if got := marker("a --> <b> @x"); strings.Count(got, "-->") != 1 || strings.ContainsAny(got[4:len(got)-3], "<>@") {
		t.Errorf("got %q", got)
	}
}
