package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/joho/godotenv"

	"github.com/shinderuman/kindle-automation/internal/checks"
	"github.com/shinderuman/kindle-automation/internal/gist"
	"github.com/shinderuman/kindle-automation/internal/logging"
	"github.com/shinderuman/kindle-automation/internal/notification"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

type checkServices struct {
	openStore   func(context.Context, map[string]string) (storage.ObjectStore, error)
	newGist     func(string) gist.GistUpdater
	newNotifier func(map[string]string, *slog.Logger) checks.Notifier
}

func (c commands) runChecks(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	kind := checks.Kind(args[1])
	switch kind {
	case checks.Sale, checks.NewRelease, checks.PaperToKindle:
	default:
		fmt.Fprintf(stderr, "usage: kindle-automation %s sale|new-release|paper-to-kindle\n", args[0])
		return 2
	}
	env, err := godotenv.Read(".env")
	if err != nil {
		fmt.Fprintln(stderr, "cannot read .env")
		return 2
	}
	logger := logging.New(stdout, slog.LevelInfo)
	if err := c.executeCheck(ctx, args[0], kind, logger, stderr, env); err != nil {
		logging.New(stderr, slog.LevelError).Error("check_error", "command", args[0], "check", kind, "error", err.Error())
		return 1
	}
	return 0
}

func (c commands) executeCheck(ctx context.Context, command string, kind checks.Kind,
	logger *slog.Logger, stderr io.Writer, env map[string]string) error {
	for _, key := range []string{"S3_BUCKET", "AWS_PROFILE", "AWS_REGION"} {
		if strings.TrimSpace(env[key]) == "" {
			return fmt.Errorf("%s is required in .env", key)
		}
	}
	store, err := c.services.openStore(ctx, env)
	if err != nil {
		return err
	}
	keys := checks.ObjectKeys()
	settings, err := checks.LoadConfig(ctx, store, keys.CheckerConfig, kind, command == "gist")
	if err != nil {
		return err
	}
	if command != "gist" && !checks.Enabled(settings, kind) {
		logger.Info("check_disabled", "check", kind)
		return nil
	}
	if strings.TrimSpace(env["GITHUB_TOKEN"]) == "" {
		return fmt.Errorf("GITHUB_TOKEN is required in .env")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("find checker state directory: %w", err)
	}
	bucketID := sha256.Sum256([]byte(env["S3_BUCKET"]))
	path := filepath.Join(dir, "kindle-automation", fmt.Sprintf("candidates-%x.json", bucketID))
	journal := checks.NewCandidateJournal(path)
	updater := c.services.newGist(env["GITHUB_TOKEN"])
	if command == "gist" {
		return checks.New(store, keys, nil, settings, nil, nil, updater, "", logger, journal).RefreshGist(ctx, kind)
	}
	if settings.PaperGistError != nil {
		logger.Warn("paper_gist_config_invalid", "error", settings.PaperGistError)
	}
	var keywords []string
	if kind == checks.NewRelease {
		keywords, err = checks.LoadKeywords(ctx, store, keys.Excluded)
		if err != nil {
			return err
		}
	}
	for _, key := range []string{"SLACK_BOT_TOKEN", "SLACK_NOTICE_CHANNEL", "MASTODON_SERVER", "MASTODON_ACCESS_TOKEN"} {
		if strings.TrimSpace(env[key]) == "" {
			return fmt.Errorf("%s is required in .env", key)
		}
	}
	mastodon, err := url.Parse(env["MASTODON_SERVER"])
	if err != nil || mastodon.Scheme != "https" || mastodon.Hostname() == "" || mastodon.User != nil ||
		mastodon.ForceQuery || mastodon.RawQuery != "" || strings.Contains(env["MASTODON_SERVER"], "#") {
		return fmt.Errorf("MASTODON_SERVER must be an HTTPS URL without user info, query, or fragment")
	}
	notifier := c.services.newNotifier(env, logger)
	runner := checks.New(store, keys, c.amazonCatalog(stderr), settings, keywords, notifier, updater, env["AMAZON_PARTNER_TAG"], logger, journal)
	return runner.Run(ctx, kind)
}

func openS3Store(ctx context.Context, env map[string]string) (storage.ObjectStore, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithSharedConfigProfile(env["AWS_PROFILE"]),
		awsconfig.WithRegion(env["AWS_REGION"]))
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	return storage.NewS3Store(s3.NewFromConfig(cfg), env["S3_BUCKET"]), nil
}

func newNotifier(env map[string]string, logger *slog.Logger) checks.Notifier {
	return notification.NewNotifier(
		notification.NewSlackSender(env["SLACK_BOT_TOKEN"], env["SLACK_NOTICE_CHANNEL"]),
		notification.NewMastodonSender(env["MASTODON_SERVER"], env["MASTODON_ACCESS_TOKEN"]),
		logger,
	)
}
