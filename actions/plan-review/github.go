package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type github struct {
	api     string
	graphql string
	token   string
	repo    string
	client  *http.Client
}

func newGitHub(cfg config) github {
	return github{
		api: strings.TrimRight(cfg.githubAPI, "/"), graphql: cfg.githubGraphQL, token: cfg.githubToken, repo: cfg.repo,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// upsert edits this action's comment on a pull request, or creates it.
func (g github) upsert(ctx context.Context, pr int, name, body string) (string, error) {
	me, err := g.login(ctx)
	if err != nil {
		return "", fmt.Errorf("find out whose token this is: %w", err)
	}
	mine, err := g.find(ctx, pr, me, marker(name))
	if err != nil {
		return "", fmt.Errorf("list comments: %w", err)
	}
	payload := map[string]string{"body": body}
	if mine != 0 {
		if err := g.call(ctx, http.MethodPatch, fmt.Sprintf("%s/repos/%s/issues/comments/%d", g.api, g.repo, mine), payload, nil); err != nil {
			return "", fmt.Errorf("update the comment: %w", err)
		}
		return "updated", nil
	}
	if err := g.call(ctx, http.MethodPost, fmt.Sprintf("%s/repos/%s/issues/%d/comments", g.api, g.repo, pr), payload, nil); err != nil {
		return "", fmt.Errorf("create the comment: %w", err)
	}
	return "created", nil
}

// login asks who the token belongs to. GraphQL, because the REST endpoint for
// this refuses the token a workflow gets.
func (g github) login(ctx context.Context) (string, error) {
	var out struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
	}
	if err := g.call(ctx, http.MethodPost, g.graphql, map[string]string{"query": "query { viewer { login } }"}, &out); err != nil {
		return "", err
	}
	if out.Data.Viewer.Login == "" {
		return "", errors.New("GitHub did not say")
	}
	return out.Data.Viewer.Login, nil
}

// find returns the id of the comment to edit, or 0. Two things have to hold.
// The author check stops a comment somebody else wrote from being adopted. The
// marker has to be the very first line, because another workflow with the same
// identity may quote a plan, and a plan can contain the marker.
func (g github) find(ctx context.Context, pr int, me, mark string) (int64, error) {
	const perPage = 100
	for page := 1; ; page++ {
		var comments []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		url := fmt.Sprintf("%s/repos/%s/issues/%d/comments?per_page=%d&page=%d", g.api, g.repo, pr, perPage, page)
		if err := g.call(ctx, http.MethodGet, url, nil, &comments); err != nil {
			return 0, err
		}
		for _, c := range comments {
			first, _, _ := strings.Cut(c.Body, "\n")
			if c.User.Login == me && strings.TrimSpace(first) == mark {
				return c.ID, nil
			}
		}
		if len(comments) < perPage {
			return 0, nil
		}
	}
}

func (g github) call(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		if resp.StatusCode == http.StatusForbidden {
			return errors.New("GitHub answered 403; does the job have pull-requests: write?")
		}
		return fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
