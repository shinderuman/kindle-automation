package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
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

const usage = "usage: kindle-automation product ASIN | search [-scope kindle|books] AUTHOR | check KIND | gist KIND"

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

func (c commands) amazonCatalog(stderr io.Writer) catalog {
	if c.catalog != nil {
		return c.catalog
	}
	client := amazon.NewClient()
	if configDir, err := os.UserConfigDir(); err == nil {
		if err := client.LoadAgeSession(filepath.Join(configDir, "kindle-automation", "amazon-age.json")); err != nil {
			fmt.Fprintln(stderr, err)
		}
	}
	return client
}

func (c commands) run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	if len(args) < 2 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "check", "gist":
		return c.runChecks(ctx, args, stdout, stderr)
	case "product":
		return c.product(ctx, args[1:], stdout, stderr)
	case "search":
		return c.search(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
}

func (c commands) product(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	asin := strings.ToUpper(args[0])
	if len(args) != 1 || !amazon.ValidASIN(asin) {
		fmt.Fprintln(stderr, "usage: kindle-automation product ASIN (10 ASCII letters or digits)")
		return 2
	}
	client := c.amazonCatalog(stderr)
	product, err := client.Product(ctx, asin)
	var verification *amazon.AgeVerification
	if errors.As(err, &verification) && c.confirmAge != nil {
		accepted := c.confirmAge(ctx, stderr)
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if accepted {
			product, err = client.ConfirmAge(ctx, asin, verification)
		}
	}
	return writeResult(stdout, stderr, product, err)
}

func (c commands) search(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("search", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, "usage: kindle-automation search [-scope kindle|books] AUTHOR") }
	scope := flags.String("scope", "kindle", "Amazon search department")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	author := strings.TrimSpace(strings.Join(flags.Args(), " "))
	if author == "" || (*scope != "kindle" && *scope != "books") {
		flags.Usage()
		return 2
	}
	results, err := c.amazonCatalog(stderr).Search(ctx, author, *scope)
	return writeResult(stdout, stderr, results, err)
}

func writeResult(stdout, stderr io.Writer, result any, err error) int {
	if err == nil {
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		err = encoder.Encode(result)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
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
