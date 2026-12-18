package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/checks"
	"github.com/shinderuman/kindle-automation/internal/gist"
)

const usage = "usage: kindle-automation check sale|new-release|paper-to-kindle"

type catalog interface {
	checks.Catalog
	ConfirmAge(context.Context, string, *amazon.AgeVerification) (amazon.Product, error)
}

type commands struct {
	catalog    catalog
	confirmAge func(context.Context, io.Writer) bool
	services   checkServices
}

func Run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cli := commands{
		confirmAge: func(ctx context.Context, output io.Writer) bool {
			return confirmAmazonAge(ctx, os.Stdin, output)
		},
		services: checkServices{
			openStore:   openS3Store,
			newGist:     func(token string) gist.GistUpdater { return gist.NewGitHubClient(token) },
			newNotifier: newNotifier,
		},
	}
	return cli.run(ctx, os.Args[1:], os.Stdout, os.Stderr)
}

func (c commands) amazonCatalog(stderr io.Writer) checks.Catalog {
	if c.catalog == nil {
		client := amazon.NewClient()
		if configDir, err := os.UserConfigDir(); err == nil {
			if err := client.LoadAgeSession(filepath.Join(configDir, "kindle-automation", "amazon-age.json")); err != nil {
				fmt.Fprintln(stderr, err)
			}
		}
		c.catalog = client
	}
	if c.confirmAge == nil {
		return c.catalog
	}
	return &interactiveCatalog{catalog: c.catalog, confirm: func(ctx context.Context) bool {
		return c.confirmAge(ctx, stderr)
	}}
}

type interactiveCatalog struct {
	catalog
	confirm func(context.Context) bool
}

func (c *interactiveCatalog) Product(ctx context.Context, asin string) (amazon.Product, error) {
	product, err := c.catalog.Product(ctx, asin)
	var verification *amazon.AgeVerification
	if c.confirm == nil || !errors.As(err, &verification) {
		return product, err
	}
	confirm := c.confirm
	c.confirm = nil
	accepted := confirm(ctx)
	if ctx.Err() != nil {
		return amazon.Product{}, ctx.Err()
	}
	if !accepted {
		return product, err
	}
	return c.ConfirmAge(ctx, asin, verification)
}

func (c commands) run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	if len(args) != 2 || args[0] != "check" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return c.runCheck(ctx, checks.Kind(args[1]), stdout, stderr)
}

func confirmAmazonAge(ctx context.Context, input *os.File, output io.Writer) bool {
	if !term.IsTerminal(int(input.Fd())) {
		return false
	}
	fmt.Fprint(output, "Amazon.co.jpの年齢確認です。18歳以上で、このセッションの確認済み状態をMacに保存する方は yes と入力してください: ")
	return readAgeConfirmation(ctx, int(input.Fd()))
}

func readAgeConfirmation(ctx context.Context, fd int) bool {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var answer strings.Builder
	var input [128]byte
	for ctx.Err() == nil {
		ready, err := unix.Poll(poll, 100)
		if err == unix.EINTR || err == nil && ready == 0 {
			continue
		}
		if err != nil || poll[0].Revents&unix.POLLIN == 0 || ctx.Err() != nil {
			return false
		}
		n, err := unix.Read(fd, input[:])
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil || n == 0 {
			return false
		}
		line, _, complete := strings.Cut(string(input[:n]), "\n")
		answer.WriteString(line)
		if complete {
			return ctx.Err() == nil && strings.TrimSpace(answer.String()) == "yes"
		}
	}
	return false
}
