package amazon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/PuerkitoBio/goquery"
)

const confirmAgePath = "/black-curtain/save-eligibility/black-curtain"

type AgeVerification struct {
	responseError
	link    *url.URL
	referer *url.URL
}

type ageSession struct {
	SessionID   string    `json:"session_id"`
	BrowserID   string    `json:"browser_id"`
	Token       string    `json:"token"`
	TokenQuoted bool      `json:"token_quoted,omitempty"`
	Expires     time.Time `json:"expires"`
}

type amazonCookieJar struct {
	*cookiejar.Jar
}

func (j amazonCookieJar) Cookies(origin *url.URL) []*http.Cookie {
	if !amazonJapanURL(origin) {
		return nil
	}
	return j.Jar.Cookies(origin)
}

func (j amazonCookieJar) SetCookies(origin *url.URL, cookies []*http.Cookie) {
	if amazonJapanURL(origin) {
		j.Jar.SetCookies(origin, cookies)
	}
}

func (c *Client) LoadAgeSession(file string) error {
	c.ageSessionFile = file
	c.ageSessionLoaded = false
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Amazon age session: %w", err)
	}
	var saved ageSession
	if json.Unmarshal(data, &saved) != nil || saved.SessionID == "" || saved.BrowserID == "" ||
		saved.Token == "" || saved.Expires.IsZero() {
		return fmt.Errorf("invalid Amazon age session")
	}
	if !saved.Expires.After(time.Now()) {
		return nil
	}
	origin := &url.URL{Scheme: "https", Host: "www.amazon.co.jp"}
	cookies := []*http.Cookie{
		{Name: "session-id", Value: saved.SessionID, Domain: ".amazon.co.jp", Secure: true, Path: "/", Expires: saved.Expires},
		{Name: "session-token", Value: saved.Token, Quoted: saved.TokenQuoted, Domain: ".amazon.co.jp", Secure: true, Path: "/", Expires: saved.Expires},
		{Name: "ubid-acbjp", Value: saved.BrowserID, Domain: ".amazon.co.jp", Secure: true, Path: "/", Expires: saved.Expires},
	}
	for _, cookie := range cookies {
		if cookie.Valid() != nil {
			return fmt.Errorf("invalid Amazon age session")
		}
	}
	c.http.Jar.SetCookies(origin, cookies)
	c.ageSessionLoaded = true
	return nil
}

func ageConfirmationLink(doc *goquery.Document, gate *url.URL) *url.URL {
	if !amazonJapanURL(gate) {
		return nil
	}
	var confirmation *url.URL
	doc.Find("a[href]").EachWithBreak(func(_ int, link *goquery.Selection) bool {
		if nodeText(link) != "はい" {
			return true
		}
		href, _ := link.Attr("href")
		target, err := gate.Parse(href)
		if err == nil && amazonJapanURL(target) && target.Path == confirmAgePath {
			confirmation = target
			return false
		}
		return true
	})
	return confirmation
}

func amazonJapanURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.Host == "www.amazon.co.jp" && u.User == nil
}

func (c *Client) ConfirmAge(ctx context.Context, asin string, verification *AgeVerification) (Product, error) {
	if c.ageSessionFile == "" {
		return Product{}, fmt.Errorf("age state path is unavailable")
	}
	if verification == nil || !amazonJapanURL(verification.link) || !amazonJapanURL(verification.referer) ||
		verification.link.Path != confirmAgePath {
		return Product{}, fmt.Errorf("invalid Amazon age confirmation link")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, verification.link.String(), nil)
	if err != nil {
		return Product{}, fmt.Errorf("create age confirmation request: %w", err)
	}
	setHeaders(req)
	req.Header.Set("Referer", verification.referer.String())

	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return Product{}, fmt.Errorf("request Amazon age confirmation: %w", err)
	}
	resp.Body.Close()
	target, err := resp.Location()
	if resp.StatusCode != http.StatusFound || err != nil || !amazonJapanURL(target) || asinFromLink(target.String()) != asin {
		return Product{}, fmt.Errorf("age confirmation did not return to the Amazon product (HTTP %d)", resp.StatusCode)
	}

	saved := ageSession{}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "session-token" && cookie.Secure {
			saved.Token = cookie.Value
			saved.TokenQuoted = cookie.Quoted
			saved.Expires = cookie.Expires
			if cookie.MaxAge > 0 {
				saved.Expires = time.Now().Add(time.Duration(cookie.MaxAge) * time.Second)
			}
		}
	}
	for _, cookie := range c.http.Jar.Cookies(target) {
		switch cookie.Name {
		case "session-id":
			saved.SessionID = cookie.Value
		case "ubid-acbjp":
			saved.BrowserID = cookie.Value
		}
	}
	product, err := c.product(ctx, asin)
	if err != nil {
		return Product{}, err
	}
	if saved.Token == "" {
		return product, nil
	}
	if saved.SessionID == "" || saved.BrowserID == "" || !saved.Expires.After(time.Now()) {
		return Product{}, fmt.Errorf("no reusable age session was issued by Amazon")
	}
	if err := saveAgeSession(c.ageSessionFile, saved); err != nil {
		return Product{}, err
	}
	c.ageSessionLoaded = true
	return product, nil
}

func saveAgeSession(file string, session ageSession) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create Amazon age state directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, ".amazon-age-*")
	if err != nil {
		return fmt.Errorf("create Amazon age state file: %w", err)
	}
	defer os.Remove(temp.Name())
	writeErr := json.NewEncoder(temp).Encode(session)
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return fmt.Errorf("write Amazon age state: %w", err)
	}
	if err := os.Rename(temp.Name(), file); err != nil {
		return fmt.Errorf("save Amazon age state: %w", err)
	}
	return nil
}
