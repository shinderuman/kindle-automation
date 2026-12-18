package gist

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const (
	githubTimeout   = 10 * time.Second
	defaultGistURL  = "https://api.github.com/gists"
	githubUserAgent = "kindle-automation-gist-updater"
	githubAccept    = "application/vnd.github+json"
)

type GistUpdater interface {
	Update(ctx context.Context, gistID, filename, markdown string) error
}

type GitHubClient struct {
	token   string
	client  *http.Client
	baseURL string
}

func NewGitHubClient(token string) *GitHubClient {
	return &GitHubClient{
		token:   token,
		client:  &http.Client{Timeout: githubTimeout},
		baseURL: defaultGistURL,
	}
}

type gistFileContent struct {
	Content string `json:"content"`
}

type gistPayload struct {
	Files map[string]gistFileContent `json:"files"`
}

func (c *GitHubClient) Update(ctx context.Context, gistID, filename, markdown string) error {
	body, err := json.Marshal(gistPayload{
		Files: map[string]gistFileContent{filename: {Content: markdown}},
	})
	if err != nil {
		return fmt.Errorf("marshal gist payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.baseURL+"/"+url.PathEscape(gistID), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build gist request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", githubAccept)
	req.Header.Set("User-Agent", githubUserAgent)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("gist request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}
	return fmt.Errorf("gist api HTTP %d", resp.StatusCode)
}
