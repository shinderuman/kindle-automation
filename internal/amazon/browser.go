package amazon

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/chromedp/chromedp"
)

func (c *Client) StartSearch(ctx context.Context) error {
	allocator, stop := chromedp.NewExecAllocator(ctx,
		chromedp.ExecPath("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"),
		chromedp.Headless, chromedp.NoFirstRun, chromedp.NoDefaultBrowserCheck)
	browser, closeBrowser := chromedp.NewContext(allocator)
	c.closeSearch = func() {
		closeBrowser()
		stop()
	}
	if err := chromedp.Do(browser); err != nil {
		c.Close()
		return fmt.Errorf("start search Chrome: %w", err)
	}
	c.searchPage = func(ctx context.Context, path string) (*goquery.Document, responseError, error) {
		return fetchBrowserPage(ctx, browser, c.baseURL+path)
	}
	return nil
}

func (c *Client) Close() {
	if c.closeSearch != nil {
		c.closeSearch()
		c.closeSearch = nil
		c.searchPage = nil
	}
}

func fetchBrowserPage(ctx, browser context.Context, address string) (*goquery.Document, responseError, error) {
	request, cancel := context.WithTimeout(browser, 25*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	response, err := chromedp.RunResponse(request, chromedp.Navigate(address))
	if err != nil {
		return nil, responseError{code: "request_failed"}, fmt.Errorf("navigate Amazon search: %w", err)
	}
	if response == nil {
		meta := responseError{code: "request_failed"}
		return nil, meta, meta
	}
	meta := responseError{status: int(response.Status), contentType: response.MimeType}
	for name, value := range response.Headers {
		if strings.EqualFold(name, "Retry-After") {
			meta.retryAfter = retryAfterDelay(fmt.Sprint(value))
		}
	}
	location, err := chromedp.Run(request, chromedp.Location())
	if err != nil {
		meta.code = "request_failed"
		return nil, meta, err
	}
	final, err := url.Parse(location)
	if err != nil || !amazonJapanURL(final) {
		meta.code = "unexpected_html_redirect"
		return nil, meta, meta
	}
	meta.finalPath = final.EscapedPath()
	body, err := chromedp.Run(request, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		meta.code = "body_read_failed"
		return nil, meta, err
	}
	meta.bytes = len(body)
	if meta.bytes > maxBody {
		meta.code = "body_too_large"
		return nil, meta, meta
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		meta.code = "html_parse_failed"
		return nil, meta, err
	}
	if meta.code = classifyPage(doc, meta.finalPath, meta.status); meta.code != "" {
		return nil, meta, meta
	}
	return doc, meta, nil
}
