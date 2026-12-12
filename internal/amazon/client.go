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
	baseURL        string
	http           *http.Client
	ageSessionFile string
	wait           func(context.Context, time.Duration) error
}

type responseError struct {
	code        string
	status      int
	finalPath   string
	contentType string
	bytes       int
	reload      *time.Duration
	retryAfter  time.Duration
}

func (e responseError) Error() string {
	return fmt.Sprintf("Amazon: %s (HTTP %d, path %s, type %q, %d bytes)",
		e.code, e.status, e.finalPath, e.contentType, e.bytes)
}

var errAccessRestricted = errors.New("access restricted by Amazon")

func (e responseError) Is(target error) bool {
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

func sameSearchReload(doc *goquery.Document, current, requested *url.URL) *time.Duration {
	if !amazonJapanURL(current) || current.Path != "/s" ||
		current.Query().Encode() != requested.Query().Encode() {
		return nil
	}
	wait, location := refreshDirective(doc.Find("meta[http-equiv='refresh' i]").First())
	seconds, err := strconv.ParseFloat(strings.TrimSpace(wait), 64)
	if err != nil || !(seconds >= 0 && seconds <= 2) {
		return nil
	}
	if location != "" {
		target, err := current.Parse(location)
		if err != nil || !amazonJapanURL(target) || target.Path != current.Path ||
			target.Query().Encode() != current.Query().Encode() {
			return nil
		}
	}
	delay := time.Duration(seconds * float64(time.Second))
	return &delay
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
	if !ValidASIN(asin) {
		return Product{}, fmt.Errorf("invalid ASIN %q", asin)
	}
	doc, response, err := c.fetch(ctx, "/dp/"+asin)
	if err != nil {
		return Product{}, err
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

func (c *Client) Search(ctx context.Context, author, scope string) ([]SearchHit, error) {
	keyword := strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").
		Replace(url.QueryEscape(author))
	path := "/s?k=" + keyword
	switch scope {
	case "kindle":
		path += "&i=digital-text&rh=n%3A2250738051&s=date-desc-rank"
	case "books":
		path += "&i=stripbooks&s=date-desc-rank"
	default:
		return nil, fmt.Errorf("invalid search scope %q", scope)
	}
	doc, response, err := c.fetch(ctx, path)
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

func (c *Client) fetch(ctx context.Context, path string) (*goquery.Document, responseError, error) {
	var reloadErr error
	var waited time.Duration
	for attempt := 0; ; attempt++ {
		doc, response, err := c.fetchOnce(ctx, path)
		if err == nil {
			return doc, response, nil
		}
		if ctx.Err() != nil {
			return nil, response, ctx.Err()
		}
		reload := response.reload != nil && reloadErr == nil
		if attempt == maxFetchRetries || (!reload && !response.retryable()) {
			if reloadErr != nil {
				err = fmt.Errorf("%v; search reload: %w", reloadErr, err)
			}
			return nil, response, err
		}
		delay := max(time.Second<<attempt, response.retryAfter)
		if reload {
			reloadErr = err
			delay = *response.reload
		}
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
		if meta.code == "age_verification" && resp.StatusCode == http.StatusOK {
			if confirmation := ageConfirmationLink(doc, resp.Request.URL); confirmation != nil {
				return nil, meta, &AgeVerification{responseError: meta, link: confirmation, referer: resp.Request.URL}
			}
		}
		if meta.code == "unexpected_html_redirect" {
			meta.reload = sameSearchReload(doc, resp.Request.URL, req.URL)
		}
		return nil, meta, meta
	}
	return doc, meta, nil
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
