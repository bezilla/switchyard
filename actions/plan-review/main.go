// Command plan-review reads OpenTofu or Terraform plan JSON and comments on a
// pull request with what is risky in it. Fixed rules decide what is risky. A
// model behind a Switchyard gateway explains it, and is optional.
//
// It is run by action.yml, and configured by environment variables so that no
// input is ever part of a shell command. It uses the standard library only.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type config struct {
	plans     string
	name      string
	commit    string
	endpoint  string
	apiKey    string
	maxTokens int
	timeout   time.Duration

	dryRun             bool
	commentFile        string
	requireExplanation bool

	repo          string
	pullRequest   int
	githubToken   string
	githubAPI     string
	githubGraphQL string
	stepSummary   string
	inActions     bool
}

func main() {
	if err := run(context.Background(), os.Getenv, os.Stdout); err != nil {
		fmt.Printf("::error title=plan-review::%s\n", plain(err.Error()))
		os.Exit(1)
	}
}

func loadConfig(env func(string) string) (config, error) {
	in := func(name, fallback string) string {
		if v := strings.TrimSpace(env("PLAN_REVIEW_" + name)); v != "" {
			return v
		}
		return fallback
	}
	cfg := config{
		plans:         in("PLANS", ""),
		name:          in("NAME", "plan"),
		commit:        in("COMMIT", ""),
		endpoint:      in("ENDPOINT", ""),
		apiKey:        in("API_KEY", ""),
		commentFile:   in("COMMENT_FILE", ""),
		githubToken:   in("GITHUB_TOKEN", ""),
		repo:          env("GITHUB_REPOSITORY"),
		githubAPI:     env("GITHUB_API_URL"),
		githubGraphQL: env("GITHUB_GRAPHQL_URL"),
		stepSummary:   env("GITHUB_STEP_SUMMARY"),
		inActions:     env("GITHUB_ACTIONS") == "true",
	}
	if strings.ContainsFunc(cfg.apiKey, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return cfg, errors.New("api-key contains whitespace") // and could not be masked in one piece
	}

	var errs []error
	number := func(name, input, fallback string) int {
		n, err := strconv.Atoi(in(name, fallback))
		if err != nil || n < 0 {
			errs = append(errs, fmt.Errorf("%s must be a whole number", input))
		}
		return n
	}
	yes := func(name, input string) bool {
		switch in(name, "false") {
		case "true":
			return true
		case "false":
		default:
			errs = append(errs, fmt.Errorf("%s must be true or false", input))
		}
		return false
	}
	cfg.maxTokens = number("MAX_TOKENS", "max-tokens", "600")
	cfg.timeout = time.Duration(number("TIMEOUT_SECONDS", "timeout-seconds", "60")) * time.Second
	cfg.pullRequest = number("PULL_REQUEST", "pull-request", "0")
	cfg.dryRun = yes("DRY_RUN", "dry-run")
	cfg.requireExplanation = yes("REQUIRE_EXPLANATION", "require-explanation")
	if cfg.maxTokens == 0 || cfg.timeout == 0 {
		errs = append(errs, errors.New("max-tokens and timeout-seconds must be more than zero"))
	}
	if !cfg.dryRun && (cfg.pullRequest == 0 || cfg.githubToken == "" || cfg.repo == "" || cfg.githubAPI == "" || cfg.githubGraphQL == "") {
		errs = append(errs, errors.New("commenting needs a pull request and a github-token; use dry-run anywhere else"))
	}
	return cfg, errors.Join(errs...)
}

func run(ctx context.Context, env func(string) string, log io.Writer) error {
	cfg, err := loadConfig(env)
	// Before anything else is printed. Only on a runner, which turns this line
	// into a mask; anywhere else it would print the key.
	if cfg.inActions && cfg.apiKey != "" {
		_, _ = fmt.Fprintf(log, "::add-mask::%s\n", strings.ReplaceAll(cfg.apiKey, "%", "%25"))
	}
	if err != nil {
		return err
	}
	// Log lines hold counts and fixed phrases, never anything from a plan.
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(log, format+"\n", args...) }

	files, err := findPlans(cfg.plans)
	if err != nil {
		return err
	}
	units, changes, broken := make([]unit, 0, len(files)), 0, 0
	for i, name := range unitNames(files) {
		u := readUnit(name, files[i])
		units = append(units, u)
		changes += len(u.changes)
		if u.broken {
			broken++
		}
	}
	findings := review(units)
	say("read %d plan(s): %d change(s), %d finding(s)", len(units), changes, len(findings))

	var ex explanation
	switch {
	case changes == 0: // nothing to explain, so nothing is sent
	case cfg.endpoint == "" || cfg.apiKey == "":
		ex.missing = "no gateway endpoint and key are configured"
	default:
		ex = explain(ctx, cfg, newDigest(units, findings))
	}
	switch {
	case ex.missing != "":
		say("::warning title=plan-review::no explanation: %s", ex.missing)
	case ex.text != "":
		say("explanation received")
	}

	if err := publish(ctx, cfg, render(cfg, units, findings, ex), say); err != nil {
		return err
	}
	// After the comment, so that failing the job never costs the findings.
	if broken > 0 {
		return fmt.Errorf("%d plan file(s) could not be read; the comment says which", broken)
	}
	if cfg.requireExplanation && ex.missing != "" {
		return errors.New("require-explanation is set and there is no explanation")
	}
	return nil
}

func publish(ctx context.Context, cfg config, body string, say func(string, ...any)) error {
	if cfg.commentFile != "" {
		if err := os.WriteFile(cfg.commentFile, []byte(body), 0o600); err != nil {
			return fmt.Errorf("write comment-file: %w", err)
		}
	}
	if !cfg.dryRun {
		did, err := newGitHub(cfg).upsert(ctx, cfg.pullRequest, cfg.name, body)
		if err != nil {
			return err
		}
		say("comment %s", did)
		return nil
	}
	switch {
	case cfg.stepSummary != "":
		f, err := os.OpenFile(cfg.stepSummary, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("write the step summary: %w", err)
		}
		_, err = f.WriteString(body + "\n")
		if err := errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("write the step summary: %w", err)
		}
		say("dry run: the comment is in the step summary")
	case cfg.commentFile == "":
		say("%s", body)
	}
	return nil
}
