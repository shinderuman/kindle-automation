package cli

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/checks"
	"github.com/shinderuman/kindle-automation/internal/gist"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

type stubGist func(context.Context, string, string, string) error

func (f stubGist) Update(ctx context.Context, id, file, content string) error {
	return f(ctx, id, file, content)
}

type stubNotifier func(context.Context, string) error

func (f stubNotifier) Notify(ctx context.Context, message string) error {
	return f(ctx, message)
}

const baseEnv = "S3_BUCKET=fixture-bucket\nAWS_PROFILE=fixture-profile\nAWS_REGION=ap-northeast-1\nGITHUB_TOKEN=fixture-token\n"

func TestSaleCommandLoadsDotEnvAndRunsCheck(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.WriteFile(".env", []byte(baseEnv+"SLACK_BOT_TOKEN=slack-fixture\nSLACK_NOTICE_CHANNEL=fixture-channel\nMASTODON_SERVER=https://mastodon.invalid\nMASTODON_ACCESS_TOKEN=mastodon-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := storage.NewMemStore()
	keys := checks.ObjectKeys()
	store.Seed(keys.CheckerConfig, `{"SaleChecker":{"Enabled":true,"GistID":"sale","GistFilename":"sale.md","SaleThreshold":120,"PointPercent":25,"PriceChangeAmount":100},"NewReleaseChecker":{"Enabled":true,"MinPrice":"bad"}}`)
	store.Seed(keys.Unprocessed, `[{"ASIN":"B08VW446VD","Title":"作品","CurrentPrice":660,"MaxPrice":660,"Manual":true}]`)
	products, notices, gists := 0, 0, 0
	cli := commands{
		catalog: stubCatalog{product: func(_ context.Context, asin string) (amazon.Product, error) {
			products++
			if asin != "B08VW446VD" {
				t.Fatalf("unexpected ASIN %q", asin)
			}
			price := 99
			return amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "kindle"}, Title: "作品", PriceYen: &price}, nil
		}},
		services: checkServices{
			openStore: func(_ context.Context, env map[string]string) (storage.ObjectStore, error) {
				if env["AWS_PROFILE"] != "fixture-profile" || env["S3_BUCKET"] != "fixture-bucket" || env["AWS_REGION"] != "ap-northeast-1" {
					t.Fatal("store did not receive .env configuration")
				}
				return store, nil
			},
			newGist: func(token string) gist.GistUpdater {
				if token != "fixture-token" {
					t.Fatal("Gist updater did not receive the .env token")
				}
				return stubGist(func(_ context.Context, id, file, content string) error {
					gists++
					if id != "sale" || file != "sale.md" || !strings.Contains(content, "99円") {
						t.Fatalf("unexpected Gist update: %s/%s %s", id, file, content)
					}
					return nil
				})
			},
			newNotifier: func(env map[string]string, _ *slog.Logger) checks.Notifier {
				if env["SLACK_NOTICE_CHANNEL"] != "fixture-channel" || env["MASTODON_SERVER"] != "https://mastodon.invalid" {
					t.Fatal("notifier did not receive .env configuration")
				}
				return stubNotifier(func(ctx context.Context, message string) error {
					notices++
					obj, err := store.Get(ctx, keys.Unprocessed)
					if err != nil || !bytes.Contains(obj.Body, []byte(`"CurrentPrice": 99`)) || !strings.Contains(message, "561円") {
						t.Fatalf("wrong sale notification or storage order: %q; err=%v; body=%s", message, err, obj.Body)
					}
					return nil
				})
			},
		},
	}
	var stdout, stderr bytes.Buffer
	code := cli.run(t.Context(), []string{"check", "sale"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 || products != 1 || notices != 1 || gists != 1 {
		t.Fatalf("exit=%d products=%d notices=%d gists=%d stdout=%q stderr=%q", code, products, notices, gists, stdout.String(), stderr.String())
	}
}

func TestGistCommandRunsWithoutNotificationConfiguration(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.WriteFile(".env", []byte(baseEnv), 0600); err != nil {
		t.Fatal(err)
	}
	store := storage.NewMemStore()
	keys := checks.ObjectKeys()
	store.Seed(keys.CheckerConfig, `{"NewReleaseChecker":{"Enabled":false,"GistID":"authors","GistFilename":"authors.md"}}`)
	store.Seed(keys.Authors, `[{"Name":"試験作者"}]`)
	updates := 0
	cli := commands{services: checkServices{
		openStore: func(context.Context, map[string]string) (storage.ObjectStore, error) { return store, nil },
		newGist: func(string) gist.GistUpdater {
			return stubGist(func(_ context.Context, id, file, content string) error {
				updates++
				if id != "authors" || file != "authors.md" || !strings.Contains(content, "試験作者") {
					t.Fatalf("unexpected Gist update: %s/%s %s", id, file, content)
				}
				return nil
			})
		},
	}}
	var stdout, stderr bytes.Buffer
	code := cli.run(t.Context(), []string{"gist", "new-release"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 || updates != 1 {
		t.Fatalf("exit=%d updates=%d stdout=%q stderr=%q", code, updates, stdout.String(), stderr.String())
	}
}

func TestCheckFailsBeforeOpeningStoreWithInvalidDotEnv(t *testing.T) {
	for _, tt := range []struct {
		name   string
		dotEnv string
		code   int
		stderr string
	}{
		{name: "missing dotenv", code: 2, stderr: "cannot read .env"},
		{name: "missing setting", dotEnv: "AWS_PROFILE=fixture-profile\n", code: 1, stderr: "S3_BUCKET is required in .env"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if tt.dotEnv != "" {
				if err := os.WriteFile(".env", []byte(tt.dotEnv), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			code := (commands{}).run(t.Context(), []string{"check", "sale"}, &stdout, &stderr)
			if code != tt.code || stdout.Len() != 0 || !strings.Contains(stderr.String(), tt.stderr) {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestCheckRejectsMastodonURLWithQueryOrFragmentBeforeSaving(t *testing.T) {
	for _, suffix := range []string{"?profile=yes", "#profile", "#"} {
		t.Run(suffix, func(t *testing.T) {
			t.Chdir(t.TempDir())
			const env = baseEnv + "SLACK_BOT_TOKEN=stub\nSLACK_NOTICE_CHANNEL=stub\nMASTODON_ACCESS_TOKEN=stub\nMASTODON_SERVER=https://m.example/"
			if err := os.WriteFile(".env", []byte(env+suffix+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			store := storage.NewMemStore()
			store.Seed(checks.ObjectKeys().CheckerConfig, `{"SaleChecker":{"Enabled":true,"GistID":"sale","GistFilename":"sale.md","SaleThreshold":120,"PointPercent":25,"PriceChangeAmount":100}}`)
			cli := commands{services: checkServices{
				openStore: func(context.Context, map[string]string) (storage.ObjectStore, error) { return store, nil },
				newGist:   func(string) gist.GistUpdater { return nil },
				newNotifier: func(map[string]string, *slog.Logger) checks.Notifier {
					t.Fatal("notifier created with invalid URL")
					return nil
				},
			}}
			var stdout, stderr bytes.Buffer
			if code := cli.run(t.Context(), []string{"check", "sale"}, &stdout, &stderr); code != 1 ||
				!strings.Contains(stderr.String(), "MASTODON_SERVER") {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
		})
	}
}
