package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
		{name: "rejects an invalid ASIN", args: []string{"product", "bad"}, code: 2, stderrText: "product ASIN"},
		{name: "rejects extra product arguments", args: []string{"product", "B08VW446VD", "extra"}, code: 2, stderrText: "product ASIN"},
		{name: "prints search help", args: []string{"search", "--help"}, stderrText: "search [-scope kindle|books]"},
		{name: "rejects unknown search flags", args: []string{"search", "-invalid"}, code: 2, stderrText: "flag provided but not defined"},
		{name: "rejects an invalid search scope", args: []string{"search", "-scope", "other", "Cuvie"}, code: 2, stderrText: "search [-scope kindle|books]"},
		{name: "rejects a missing author", args: []string{"search", "-scope", "books"}, code: 2, stderrText: "search [-scope kindle|books]"},
		{name: "rejects an unknown check", args: []string{"check", "unknown"}, code: 2, stderrText: "check sale|new-release|paper-to-kindle"},
		{name: "rejects extra Gist arguments", args: []string{"gist", "sale", "extra"}, code: 2, stderrText: usage},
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

func TestProductNormalizesASINAndWritesJSON(t *testing.T) {
	const asin = "B08VW446VD"
	cli := commands{catalog: stubCatalog{product: func(_ context.Context, requested string) (amazon.Product, error) {
		if requested != asin {
			t.Fatalf("ASIN=%q, want %q", requested, asin)
		}
		price := 99
		return amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "kindle"}, Title: "作品 & 作者", PriceYen: &price}, nil
	}}}
	var stdout, stderr bytes.Buffer
	code := cli.run(t.Context(), []string{"product", "b08vw446vd"}, &stdout, &stderr)
	var result amazon.Product
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || code != 0 || stderr.Len() != 0 ||
		result.ASIN != asin || result.PriceYen == nil || *result.PriceYen != 99 || !strings.Contains(stdout.String(), "作品 & 作者") {
		t.Fatalf("exit=%d stdout=%q stderr=%q JSON error=%v", code, stdout.String(), stderr.String(), err)
	}
}

func TestProductOnlyConfirmsAgeWithConsent(t *testing.T) {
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
			var stdout, stderr bytes.Buffer
			code := cli.run(t.Context(), []string{"product", asin}, &stdout, &stderr)
			if prompts != 1 {
				t.Fatalf("prompts=%d", prompts)
			}
			if consent {
				if code != 0 || confirmations != 1 || !strings.Contains(stdout.String(), asin) || stderr.Len() != 0 {
					t.Fatalf("exit=%d confirmations=%d stdout=%q stderr=%q", code, confirmations, stdout.String(), stderr.String())
				}
			} else if code != 1 || confirmations != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), verification.Error()) {
				t.Fatalf("exit=%d confirmations=%d stdout=%q stderr=%q", code, confirmations, stdout.String(), stderr.String())
			}
		})
	}
}

func TestSearchPassesAuthorAndScopeAndWritesJSON(t *testing.T) {
	for _, tt := range []struct {
		args  []string
		scope string
	}{
		{args: []string{"search", "篠浦", "知螺"}, scope: "kindle"},
		{args: []string{"search", "-scope", "books", "篠浦 知螺"}, scope: "books"},
	} {
		t.Run(tt.scope, func(t *testing.T) {
			const asin = "B0GT2KKGD7"
			cli := commands{catalog: stubCatalog{search: func(_ context.Context, author, scope string) ([]amazon.SearchHit, error) {
				if author != "篠浦 知螺" || scope != tt.scope {
					t.Fatalf("author=%q scope=%q", author, scope)
				}
				return []amazon.SearchHit{{Edition: amazon.Edition{ASIN: asin, Format: "paper"}}}, nil
			}}}
			var stdout, stderr bytes.Buffer
			code := cli.run(t.Context(), tt.args, &stdout, &stderr)
			var results []amazon.SearchHit
			if err := json.Unmarshal(stdout.Bytes(), &results); err != nil || code != 0 || stderr.Len() != 0 ||
				len(results) != 1 || results[0].ASIN != asin || results[0].Format != "paper" {
				t.Fatalf("exit=%d stdout=%q stderr=%q JSON error=%v", code, stdout.String(), stderr.String(), err)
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

func TestSearchReportsUpstreamErrorOnStderr(t *testing.T) {
	cli := commands{catalog: stubCatalog{search: func(context.Context, string, string) ([]amazon.SearchHit, error) {
		return nil, errors.New("Amazon unavailable")
	}}}
	var stdout, stderr bytes.Buffer
	code := cli.run(t.Context(), []string{"search", "Cuvie"}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || stderr.String() != "Amazon unavailable\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
