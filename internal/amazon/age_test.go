package amazon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfirmedAgeStateIsReusedByAnotherClient(t *testing.T) {
	ctx := t.Context()
	const asin = "B0FP14RH57"
	const detail = "/dp/" + asin
	const gate = "/black-curtain/black-curtain"
	file := filepath.Join(t.TempDir(), "age.json")
	confirmed := 0
	eligible := false

	transport := testTransport(func(req *http.Request) (*http.Response, error) {
		headers := http.Header{"Content-Type": {"text/html; charset=utf-8"}}
		body := ""
		status := http.StatusOK
		switch req.URL.Path {
		case detail:
			sid, sidErr := req.Cookie("session-id")
			token, tokenErr := req.Cookie("session-token")
			bid, bidErr := req.Cookie("ubid-acbjp")
			if !eligible || sidErr != nil || tokenErr != nil || bidErr != nil || sid.Value != "anonymous-id" ||
				token.Value != "confirmed-token" || !token.Quoted || bid.Value != "anonymous-browser" {
				status = http.StatusFound
				headers.Set("Location", gate)
				headers.Set("Set-Cookie", "session-id=anonymous-id; Domain=.amazon.co.jp; Path=/; Secure")
			} else {
				body = `<link rel="canonical" href="/dp/B0FP14RH57"><h1 id="productTitle">確認済み商品</h1>`
			}
		case gate:
			body = `<a href="/black-curtain/save-eligibility/black-curtain?return=product">はい</a>`
			headers.Set("Set-Cookie", "ubid-acbjp=anonymous-browser; Domain=.amazon.co.jp; Path=/; Secure")
		case confirmAgePath:
			confirmed++
			eligible = true
			sid, sidErr := req.Cookie("session-id")
			if sidErr != nil || sid.Value != "anonymous-id" {
				t.Error("confirmation request lost its original session")
			}
			if req.Referer() != baseURL+gate {
				t.Error("confirmation request lost its age page referer")
			}
			status = http.StatusFound
			headers.Set("Location", detail)
			if confirmed == 1 {
				headers.Set("Set-Cookie", `session-token="confirmed-token"; Domain=.amazon.co.jp; Path=/; Max-Age=86400; Secure`)
			}
		default:
			t.Fatalf("unexpected request path %s", req.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	create := func() *Client {
		client := NewClient()
		client.http.Transport = transport
		if err := client.LoadAgeSession(file); err != nil {
			t.Fatal(err)
		}
		return client
	}

	client := create()
	_, err := client.Product(ctx, asin)
	var verification *AgeVerification
	if !errors.As(err, &verification) || confirmed != 0 {
		t.Fatalf("initial product did not require confirmation: %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("age state was saved before confirmation: %v", err)
	}
	if p, err := client.ConfirmAge(ctx, asin, verification); err != nil || p.ASIN != asin {
		t.Fatalf("confirmed product = %+v; error = %v", p, err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("age state is not private: %v, %v", info, err)
	}
	reloaded := create()
	if p, err := reloaded.Product(ctx, asin); err != nil || p.ASIN != asin || confirmed != 1 {
		t.Fatalf("loaded product = %+v; confirmations = %d; error = %v", p, confirmed, err)
	}
	if cookies := reloaded.http.Jar.Cookies(&url.URL{Scheme: "https", Host: "other.amazon.co.jp"}); len(cookies) != 0 {
		t.Fatalf("age session was available to a different host")
	}
	eligible = false
	if p, err := reloaded.Product(ctx, asin); err != nil || p.ASIN != asin {
		t.Fatalf("renewed product = %+v; error = %v", p, err)
	}
	if p, err := create().Product(ctx, asin); err != nil || p.ASIN != asin || confirmed != 2 {
		t.Fatalf("reused product = %+v; confirmations = %d; error = %v", p, confirmed, err)
	}
}

func TestAgeConfirmationLinkMustStayOnTheOfficialEndpoint(t *testing.T) {
	const page = `<a href="https://other.amazon.co.jp/black-curtain/save-eligibility/black-curtain">はい</a>`
	client := serve(200, "/black-curtain/black-curtain", page)
	_, err := client.Product(context.Background(), "B0FP14RH57")
	var verification *AgeVerification
	var classified responseError
	if errors.As(err, &verification) || !errors.As(err, &classified) || classified.code != "age_verification" {
		t.Fatalf("age classification or link validation failed: %v", err)
	}
}
