package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
)

type stubCatalog struct {
	product func(context.Context, string) (amazon.Product, error)
	search  func(context.Context, string, string) ([]amazon.SearchHit, error)
	confirm func(context.Context, string, *amazon.AgeVerification) (amazon.Product, error)
}

func (s stubCatalog) Product(ctx context.Context, asin string) (amazon.Product, error) {
	return s.product(ctx, asin)
}

func (s stubCatalog) Search(ctx context.Context, author, scope string) ([]amazon.SearchHit, error) {
	return s.search(ctx, author, scope)
}

func (s stubCatalog) ConfirmAge(ctx context.Context, asin string, verification *amazon.AgeVerification) (amazon.Product, error) {
	return s.confirm(ctx, asin, verification)
}

func TestUsageAndInvalidArguments(t *testing.T) {
	for _, tt := range []struct {
		name       string
		args       []string
		code       int
		stdoutText string
		stderrText string
	}{
		{name: "prints help to stdout", args: []string{"--help"}, stdoutText: usage},
		{name: "rejects a missing command", code: 2, stderrText: usage},
		{name: "rejects an unknown command", args: []string{"unknown", "target"}, code: 2, stderrText: usage},
		{name: "rejects product", args: []string{"product", "B08VW446VD"}, code: 2, stderrText: usage},
		{name: "rejects search", args: []string{"search", "作者"}, code: 2, stderrText: usage},
		{name: "rejects a missing kind", args: []string{"check"}, code: 2, stderrText: usage},
		{name: "rejects an unknown check", args: []string{"check", "unknown"}, code: 2, stderrText: "check sale|new-release|paper-to-kindle"},
		{name: "rejects standalone Gist updates", args: []string{"gist", "new-release"}, code: 2, stderrText: usage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := (commands{}).run(t.Context(), tt.args, &stdout, &stderr)
			if code != tt.code || (tt.stdoutText == "" && stdout.Len() != 0) || !strings.Contains(stdout.String(), tt.stdoutText) ||
				(tt.stderrText == "" && stderr.Len() != 0) || !strings.Contains(stderr.String(), tt.stderrText) {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestCheckCatalogConfirmsAgeOnceWithConsent(t *testing.T) {
	for _, consent := range []bool{false, true} {
		name := "declined"
		if consent {
			name = "accepted"
		}
		t.Run(name, func(t *testing.T) {
			const asin = "B08VW446VD"
			verification := &amazon.AgeVerification{}
			prompts, confirmations := 0, 0
			cli := commands{
				catalog: stubCatalog{
					product: func(context.Context, string) (amazon.Product, error) { return amazon.Product{}, verification },
					confirm: func(_ context.Context, requested string, gate *amazon.AgeVerification) (amazon.Product, error) {
						confirmations++
						if requested != asin || gate != verification {
							t.Fatalf("wrong age confirmation arguments: %s, %p", requested, gate)
						}
						return amazon.Product{Edition: amazon.Edition{ASIN: asin}}, nil
					},
				},
				confirmAge: func(context.Context, io.Writer) bool {
					prompts++
					return consent
				},
			}
			catalog := cli.amazonCatalog(io.Discard)
			product, err := catalog.Product(t.Context(), asin)
			if consent {
				if err != nil || confirmations != 1 || product.ASIN != asin {
					t.Fatalf("confirmations=%d product=%v error=%v", confirmations, product, err)
				}
			} else if confirmations != 0 || !errors.Is(err, verification) {
				t.Fatalf("confirmations=%d error=%v", confirmations, err)
			}
			if _, err := catalog.Product(t.Context(), asin); !errors.Is(err, verification) || prompts != 1 {
				t.Fatalf("prompts=%d error=%v", prompts, err)
			}
		})
	}
}

func TestReadAgeConfirmationAcceptsYesAndReturnsOnCancellation(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	if _, err := writer.WriteString(" yes \n"); err != nil {
		t.Fatal(err)
	}
	if !readAgeConfirmation(t.Context(), int(reader.Fd())) {
		t.Fatal("yes was rejected")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	result := make(chan bool, 1)
	go func() { result <- readAgeConfirmation(ctx, int(reader.Fd())) }()
	select {
	case accepted := <-result:
		if accepted {
			t.Fatal("canceled prompt was accepted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("prompt remained blocked after cancellation")
	}
}
