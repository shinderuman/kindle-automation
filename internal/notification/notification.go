package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shinderuman/kindle-automation/internal/logging"
)

const (
	slackTimeout    = 5 * time.Second
	mastodonTimeout = 5 * time.Second
	defaultSlackURL = "https://slack.com/api/chat.postMessage"
)

type Sender interface {
	Send(ctx context.Context, message string) error
}

type Notifier struct {
	slack    Sender
	mastodon Sender
	logger   *slog.Logger
}

func NewNotifier(slack, mastodon Sender, logger *slog.Logger) *Notifier {
	return &Notifier{slack: slack, mastodon: mastodon, logger: logger}
}

func (n *Notifier) Notify(ctx context.Context, message string) error {
	var errs []error
	for _, target := range []struct {
		name   string
		sender Sender
	}{
		{"slack", n.slack},
		{"mastodon", n.mastodon},
	} {
		if target.sender == nil {
			continue
		}
		if err := target.sender.Send(ctx, message); err != nil {
			n.logFailure(target.name, err)
			errs = append(errs, fmt.Errorf("%s: %w", target.name, err))
			continue
		}
		n.logSuccess(target.name)
	}
	return errors.Join(errs...)
}

func (n *Notifier) logFailure(channel string, err error) {
	if n.logger == nil {
		return
	}
	n.logger.LogAttrs(context.Background(), slog.LevelError, logging.EventNotificationError,
		slog.String("channel", channel),
		slog.String("error", err.Error()),
	)
}

func (n *Notifier) logSuccess(channel string) {
	if n.logger == nil {
		return
	}
	n.logger.InfoContext(context.Background(), "notification sent",
		slog.String("channel", channel),
	)
}

type SlackSender struct {
	token   string
	channel string
	client  *http.Client
	baseURL string
}

func NewSlackSender(token, channel string) *SlackSender {
	return &SlackSender{
		token:   token,
		channel: channel,
		client:  &http.Client{Timeout: slackTimeout},
		baseURL: defaultSlackURL,
	}
}

func (s *SlackSender) Send(ctx context.Context, message string) error {
	body, err := json.Marshal(map[string]string{"channel": s.channel, "text": message})
	if err != nil {
		return fmt.Errorf("marshal slack payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build slack request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("slack request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("slack http %d", resp.StatusCode)
	}
	var result struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode slack response: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("slack api error: %s", result.Error)
	}
	return nil
}

type MastodonSender struct {
	server      string
	accessToken string
	client      *http.Client
}

func NewMastodonSender(server, accessToken string) *MastodonSender {
	return &MastodonSender{
		server:      strings.TrimRight(server, "/"),
		accessToken: accessToken,
		client:      &http.Client{Timeout: mastodonTimeout},
	}
}

func (s *MastodonSender) Send(ctx context.Context, message string) error {
	form := url.Values{}
	form.Set("status", message)
	form.Set("visibility", "public")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.server+"/api/v1/statuses", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build mastodon request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.accessToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("mastodon request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("mastodon http %d", resp.StatusCode)
	}
	return nil
}
