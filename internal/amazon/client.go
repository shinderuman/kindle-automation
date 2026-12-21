package amazon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html/charset"
	"golang.org/x/net/publicsuffix"
)

const (
	baseURL    = "https://www.amazon.co.jp"
	maxBody    = 8 << 20
	userAgent  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
	acceptHTML = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"

	maxFetchRetries = 3
	maxRetryWait    = 15 * time.Second
)

type Client struct {
	baseURL          string
	http             *http.Client
	ageSessionFile   string
	ageSessionLoaded bool
	searchPage       pageFetcher
	closeSearch      func()
	wait             func(context.Context, time.Duration) error
}

type pageFetcher func(context.Context, string) (*goquery.Document, responseError, error)

type responseError struct {
	code        string
	status      int
	finalPath   string
	contentType string
	bytes       int
	retryAfter  time.Duration
	shoppingURL *url.URL
}

func (e responseError) Error() string {
	return fmt.Sprintf("Amazon: %s (HTTP %d, path %s, type %q, %d bytes)",
		e.code, e.status, e.finalPath, e.contentType, e.bytes)
}

var errAccessRestricted = errors.New("access restricted by Amazon")
var ErrSeriesPage = errors.New("series page returned by Amazon")

func (e responseError) Is(target error) bool {
	if target == ErrSeriesPage {
		return e.code == "series_page"
	}
	return target == errAccessRestricted &&
		(e.status == http.StatusTooManyRequests || e.code == "access_denied" || e.code == "captcha" ||
			e.code == "browser_verification")
}

func AccessRestricted(err error) bool {
	return errors.Is(err, errAccessRestricted)
}

func (e responseError) retryable() bool {
	switch e.code {
	case "browser_verification", "request_failed", "body_read_failed", "rate_limited", "server_error":
		return true
	case "access_denied":
		return e.status == http.StatusForbidden
	default:
		return false
	}
}

func refreshDirective(meta *goquery.Selection) (string, string) {
	content, _ := meta.Attr("content")
	wait, directive, _ := strings.Cut(content, ";")
	if strings.TrimSpace(directive) == "" {
		return wait, ""
	}
	label, value, ok := strings.Cut(directive, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(label), "url") {
		return "", ""
	}
	return wait, strings.Trim(strings.TrimSpace(value), `"'`)
}

func NewClient() *Client {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	return &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 15 * time.Second, CheckRedirect: checkRedirect, Jar: amazonCookieJar{jar}},
		wait:    waitForRetry,
	}
}

func (c *Client) Product(ctx context.Context, asin string) (Product, error) {
	product, err := c.product(ctx, asin)
	var verification *AgeVerification
	if c.ageSessionLoaded && errors.As(err, &verification) {
		return c.ConfirmAge(ctx, asin, verification)
	}
	return product, err
}

func (c *Client) product(ctx context.Context, asin string) (Product, error) {
	if !ValidASIN(asin) {
		return Product{}, fmt.Errorf("invalid ASIN %q", asin)
	}
	doc, response, err := c.fetch(ctx, "/dp/"+asin, c.fetchOnce)
	if err != nil {
		return Product{}, err
	}
	if doc.Find("#series-common-atf").Length() > 0 && doc.Find("#series-childAsin-list").Length() > 0 {
		response.code = "series_page"
		return Product{}, response
	}
	product := parseProduct(doc)
	switch {
	case product.Title == "":
		response.code = "product_title_missing"
	case product.ASIN == "":
		response.code = "product_asin_missing"
	case product.ASIN != asin:
		response.code = "product_asin_mismatch"
	default:
		return product, nil
	}
	return Product{}, response
}

func (c *Client) Search(ctx context.Context, author string) ([]SearchHit, error) {
	keyword := strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").
		Replace(url.QueryEscape(author))
	path := "/s?k=" + keyword + "&i=digital-text&rh=n%3A2250738051&s=date-desc-rank"
	if c.searchPage == nil {
		return nil, fmt.Errorf("search browser is not started")
	}
	doc, response, err := c.fetch(ctx, path, c.searchPage)
	if err != nil {
		return nil, err
	}
	hits, code := parseSearch(doc)
	if code != "" {
		response.code = code
		return nil, response
	}
	return hits, nil
}

func (c *Client) fetch(ctx context.Context, path string, fetchOnce pageFetcher) (*goquery.Document, responseError, error) {
	var waited time.Duration
	var shoppingConfirmed bool
	for attempt := 0; ; attempt++ {
		doc, response, err := fetchOnce(ctx, path)
		if err == nil {
			return doc, response, nil
		}
		if ctx.Err() != nil {
			return nil, response, ctx.Err()
		}
		if response.shoppingURL != nil && !shoppingConfirmed && attempt < maxFetchRetries {
			if confirmErr := c.confirmShopping(ctx, response.shoppingURL, c.baseURL+path); confirmErr != nil {
				return nil, response, fmt.Errorf("%w: shopping confirmation: %v", err, confirmErr)
			}
			shoppingConfirmed = true
			continue
		}
		if attempt == maxFetchRetries || !response.retryable() {
			return nil, response, err
		}
		delay := max(time.Second<<attempt, response.retryAfter)
		if delay > maxRetryWait-waited {
			return nil, response, err
		}
		if err := c.wait(ctx, delay); err != nil {
			return nil, response, err
		}
		waited += delay
	}
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	if delay == 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err()
}

func (c *Client) fetchOnce(ctx context.Context, path string) (*goquery.Document, responseError, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, responseError{}, fmt.Errorf("create Amazon request: %w", err)
	}
	setHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		meta := responseError{}
		if resp == nil {
			meta.code = "request_failed"
		}
		return nil, meta, fmt.Errorf("request Amazon: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	meta := responseError{
		status: resp.StatusCode, finalPath: resp.Request.URL.EscapedPath(),
		contentType: resp.Header.Get("Content-Type"), bytes: len(body),
		retryAfter: retryAfterDelay(resp.Header.Get("Retry-After")),
	}
	if err != nil {
		meta.code = "body_read_failed"
		return nil, meta, fmt.Errorf("%w: %w", meta, err)
	}
	if len(body) > maxBody {
		meta.code = "body_too_large"
		return nil, meta, meta
	}
	mediaType, _, _ := mime.ParseMediaType(meta.contentType)
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" {
		meta.code = responseCode(resp.StatusCode)
		if meta.code == "" {
			meta.code = "unexpected_content_type"
		}
		return nil, meta, meta
	}
	reader, err := charset.NewReader(bytes.NewReader(body), meta.contentType)
	if err != nil {
		meta.code = "html_decode_failed"
		return nil, meta, fmt.Errorf("%w: %w", meta, err)
	}
	doc, err := goquery.NewDocumentFromReader(reader)
	if err != nil {
		meta.code = "html_parse_failed"
		return nil, meta, fmt.Errorf("%w: %w", meta, err)
	}
	if meta.code = classifyPage(doc, meta.finalPath, resp.StatusCode); meta.code != "" {
		if meta.code == "captcha" && resp.StatusCode == http.StatusOK {
			meta.shoppingURL = shoppingConfirmationURL(doc, resp.Request.URL)
		}
		if meta.code == "age_verification" && resp.StatusCode == http.StatusOK {
			if confirmation := ageConfirmationLink(doc, resp.Request.URL); confirmation != nil {
				return nil, meta, &AgeVerification{responseError: meta, link: confirmation, referer: resp.Request.URL}
			}
		}
		return nil, meta, meta
	}
	return doc, meta, nil
}

func shoppingConfirmationURL(doc *goquery.Document, current *url.URL) *url.URL {
	form := doc.Find("form[action*='validateCaptcha']").First()
	if form.Length() == 0 || form.Find("input:not([type='hidden']), textarea, select, img").Length() != 0 ||
		nodeText(form.Find("button[type='submit']").First()) != "ショッピングを続ける" {
		return nil
	}
	method, _ := form.Attr("method")
	if !strings.EqualFold(method, http.MethodGet) {
		return nil
	}
	action, _ := form.Attr("action")
	target, err := current.Parse(action)
	if err != nil || !amazonJapanURL(target) || target.Path != "/errors_page/validateCaptcha" {
		return nil
	}
	query := target.Query()
	form.Find("input[type='hidden'][name]").Each(func(_ int, input *goquery.Selection) {
		name, _ := input.Attr("name")
		value, _ := input.Attr("value")
		query.Add(name, value)
	})
	target.RawQuery = query.Encode()
	return target
}

func (c *Client) confirmShopping(ctx context.Context, target *url.URL, referer string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	setHeaders(req)
	req.Header.Set("Referer", referer)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func retryAfterDelay(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(maxRetryWait/time.Second) {
			return maxRetryWait + time.Second
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(date))
	}
	return 0
}

func setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", acceptHTML)
	req.Header.Set("Accept-Language", "ja-JP,ja;q=0.9")
}

func classifyPage(doc *goquery.Document, path string, status int) string {
	title := strings.ToLower(nodeText(doc.Find("title, h1, h4").First()))
	switch {
	case strings.Contains(path, "/black-curtain/"), doc.Find("form[action*='black-curtain']").Length() > 0:
		return "age_verification"
	case doc.Find("form[action*='validateCaptcha'], #captchacharacters").Length() > 0,
		strings.Contains(title, "robot check"):
		return "captcha"
	case strings.Contains(path, "/ap/signin"):
		return "sign_in_required"
	case title == "access denied":
		return "access_denied"
	}
	if code := responseCode(status); code != "" {
		return code
	}
	if refresh := doc.Find("meta[http-equiv='refresh' i]").First(); refresh.Length() > 0 &&
		doc.Find("#productTitle, .s-main-slot").Length() == 0 {
		_, location := refreshDirective(refresh)
		if target, err := url.Parse(location); err == nil && target.Query().Has("bm-verify") {
			return "browser_verification"
		}
		return "unexpected_html_redirect"
	}
	return ""
}

func responseCode(status int) string {
	switch {
	case status == http.StatusOK:
		return ""
	case status == http.StatusForbidden:
		return "access_denied"
	case status == http.StatusNotFound || status == http.StatusGone:
		return "not_found"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status >= 500:
		return "server_error"
	default:
		return "unexpected_status"
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 5 {
		return fmt.Errorf("too many Amazon redirects")
	}
	if req.URL.Scheme != "https" || !isAmazonHost(req.URL.Hostname()) ||
		(req.URL.Port() != "" && req.URL.Port() != "443") || req.URL.User != nil {
		return fmt.Errorf("refused redirect outside Amazon Japan")
	}
	return nil
}

func isAmazonHost(host string) bool {
	host = strings.ToLower(host)
	return host == "amazon.co.jp" || strings.HasSuffix(host, ".amazon.co.jp")
}
