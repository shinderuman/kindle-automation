package amazon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func serve(status int, path, body string) *Client {
	client := NewClient()
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		final := req.Clone(req.Context())
		if path != "" {
			final.URL.Path = path
		}
		return &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: final,
		}, nil
	})
	return client
}

func TestKindlePurchaseUsesBuyBoxPriceAndHandlesMissingCoupon(t *testing.T) {
	const page = `<link rel="canonical" href="/dp/B08VW446VD">
<h1 id="productTitle">作品</h1><div id="bylineInfo">形式: Kindle版 (電子書籍)</div>
<div id="tmm-grid-swatch-KINDLE"><span class="slot-price">￥0</span><span class="slot-buyingPoints">23pt</span></div>
<div id="combinedBuyBox"><span>紙の本の価格： ￥660</span><div id="KindleALCLegacy_feature_div"><span class="a-expander-prompt">￥99で購入しますか?</span></div></div>`
	p, err := serve(200, "", page).Product(context.Background(), "B08VW446VD")
	if err != nil || p.Format != "kindle" || p.PriceYen == nil || *p.PriceYen != 99 ||
		p.HasCoupon || p.Points == nil || *p.Points != 23 {
		t.Fatalf("product = %+v, error = %v", p, err)
	}
	noPurchase := strings.ReplaceAll(page, "￥99で購入しますか?", "")
	p, err = serve(200, "", noPurchase).Product(context.Background(), "B08VW446VD")
	if err != nil || p.PriceYen != nil {
		t.Fatalf("Kindle Unlimited price = %v, error = %v", p.PriceYen, err)
	}
}

func TestKindleCouponTile(t *testing.T) {
	for _, state := range []struct{ class, label string }{
		{"unclaimed", "クーポン"},
		{"claimed", "クーポン適用済み"},
	} {
		t.Run(state.class, func(t *testing.T) {
			page := `<link rel="canonical" href="/dp/B08VW446VD">
<h1 id="productTitle">作品</h1><div id="bylineInfo">形式: Kindle版</div>
<div id="combinedBuyBox">
<span class="apex-pricetopay-accessibility-label">￥660</span>
<div class="ct-coupon-tile ` + state.class + `"><span class="ct-coupon-tile-text-content">
<span>` + state.label + `</span><span class="ct-coupon-tile-price-content">
<span class="a-size-base a-text-normal"> 32%OFF </span></span></span></div></div>`
			product, err := serve(200, "", page).Product(t.Context(), "B08VW446VD")
			if err != nil || !product.HasCoupon || product.Coupon != "32%OFF" || product.PriceYen == nil || *product.PriceYen != 660 {
				t.Fatalf("product=%+v error=%v", product, err)
			}
		})
	}
}

func TestProductUsesPaidKindlePriceAfterZeroInBuyBox(t *testing.T) {
	const page = `<link rel="canonical" href="/dp/B08VW446VD">
<h1 id="productTitle">作品</h1><div id="bylineInfo">形式: Kindle版</div>
<div id="combinedBuyBox">
<span class="apex-pricetopay-accessibility-label" data-asin="B08VW446VD">￥0</span>
<div data-csa-c-asin="B0GT2KKGD7"><span class="apex-pricetopay-accessibility-label">￥814</span></div>
</div>
<div id="Ebooks-desktop-KINDLE_ALC-prices">
<div data-asin="B0GT2KKGD7"><span id="aip-buybox-display-text">500pt</span></div>
<span id="Ebooks-desktop-KINDLE_ALC-prices-loyaltyPoints" data-asin="B08VW446VD">27pt</span>
</div>
<div id="tmm-grid-swatch-KINDLE"><span class="slot-extraMessage">￥792で購入</span></div>`
	product, err := serve(200, "", page).Product(t.Context(), "B08VW446VD")
	if err != nil || product.PriceYen == nil || *product.PriceYen != 792 || product.Points == nil || *product.Points != 27 {
		t.Fatalf("product=%+v error=%v", product, err)
	}
	product, err = serve(200, "", strings.ReplaceAll(page, "￥792で購入", "")).Product(t.Context(), "B08VW446VD")
	if err != nil || product.PriceYen != nil {
		t.Fatalf("zero-only product=%+v error=%v", product, err)
	}
}

func TestKindleOfferKeepsOwnPriceAndRejectsLinkedForeignPoints(t *testing.T) {
	const page = `<link rel="canonical" href="/dp/B08VW446VD">
<h1 id="productTitle">作品</h1><div id="bylineInfo">形式: Kindle版</div>
<div id="combinedBuyBox"><div id="KindleALCLegacy_feature_div">
<span class="a-expander-prompt" data-asin="B08VW446VD">￥792で購入<span data-asin="B0GT2KKGD7">￥814</span></span>
</div></div>
<div id="tmm-grid-swatch-KINDLE">
<a class="a-button-text" href="/dp/B0GT2KKGD7">別の版</a><span class="slot-buyingPoints">500pt</span>
</div>`
	product, err := serve(200, "", page).Product(t.Context(), "B08VW446VD")
	if err != nil || product.PriceYen == nil || *product.PriceYen != 792 || product.Points != nil {
		t.Fatalf("product=%+v error=%v", product, err)
	}
}

func TestKindleSwatchUsesOwnOfferAlongsideAuxiliaryEditionLink(t *testing.T) {
	const page = `<link rel="canonical" href="/dp/B08VW446VD">
<h1 id="productTitle">作品</h1><div id="bylineInfo">形式: Kindle版</div>
<div id="tmm-grid-swatch-KINDLE" data-asin="B08VW446VD">
<a href="/dp/B0GT2KKGD7">関連する紙版</a>
<a class="a-button-text" href="/dp/B08VW446VD"><span class="slot-price">￥792</span>
<span class="slot-buyingPoints">27pt</span></a></div>`
	product, err := serve(200, "", page).Product(t.Context(), "B08VW446VD")
	if err != nil || product.PriceYen == nil || *product.PriceYen != 792 || product.Points == nil || *product.Points != 27 {
		t.Fatalf("product=%+v error=%v", product, err)
	}
}

func TestPaperISBNAndEditionAreIndependentOfASIN(t *testing.T) {
	const page = `<link rel="canonical" href="/dp/B0GT2KKGD7">
<h1 id="productTitle">作品</h1><div id="bylineInfo">形式: コミック</div>
<div id="tmmSwatches"><div class="swatchElement">
<a class="a-button-text" href="/dp/B0HH8R286V"><span class="slot-title">Kindle版 (電子書籍)</span></a>
</div></div>
<div id="corePriceDisplay_desktop_feature_div"><span class="a-price"><span class="a-offscreen">￥814</span></span></div>
<div id="rpi-attribute-book_details-isbn10">ISBN-10 4575425044</div>
<div id="rpi-attribute-book_details-isbn13">ISBN-13 978-4575425048</div>`
	p, err := serve(200, "", page).Product(context.Background(), "B0GT2KKGD7")
	if err != nil || p.ASIN != "B0GT2KKGD7" || p.Format != "paper" || p.ISBN10 != "4575425044" ||
		p.ISBN13 != "9784575425048" || p.PriceYen == nil || *p.PriceYen != 814 ||
		len(p.Editions) != 1 || p.Editions[0].ASIN != "B0HH8R286V" || p.Editions[0].Format != "kindle" {
		t.Fatalf("product = %+v, error = %v", p, err)
	}
	noISBN := strings.ReplaceAll(strings.ReplaceAll(page, "4575425044", ""), "978-4575425048", "")
	p, err = serve(200, "", noISBN).Product(context.Background(), "B0GT2KKGD7")
	if err != nil || p.Format != "paper" || p.ISBN10 != "" || p.ISBN13 != "" {
		t.Fatalf("product without ISBN = %+v, error = %v", p, err)
	}
	withZero := strings.Replace(page, `<div id="corePriceDisplay_desktop_feature_div">`,
		`<div id="corePriceDisplay_desktop_feature_div"><span class="apex-pricetopay-accessibility-label">￥0</span>`, 1)
	withZero = strings.Replace(withZero, "形式: コミック", "<span>形式: コミック</span><span>153ページ</span>", 1)
	p, err = serve(200, "", withZero).Product(t.Context(), "B0GT2KKGD7")
	if err != nil || p.PriceYen == nil || *p.PriceYen != 814 {
		t.Fatalf("fallback price=%v error=%v", p.PriceYen, err)
	}
}

func TestSearchKeepsMixedEditionsAndParsesFutureKindlePrice(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0HH8R286V">
<div data-cy="title-recipe"><h2>作品</h2><div class="a-row"><a class="a-size-base">篠浦 知螺</a></div>
<span class="a-size-base a-color-secondary a-text-normal">2026/12/18</span></div>
<a href="/dp/B0GT2KKGD7">コミック (紙)</a><a href="/dp/B0HH8R286V">Kindle版 (電子書籍)</a>
<span data-csa-c-buying-option-type="KINDLE_ALC" data-csa-c-asin="B0HH8R286V" data-csa-c-price-to-pay="773.0"></span></div>
<div data-component-type="s-search-result" data-asin="4040765451"><h2>別の作品</h2>
<a href="/dp/4040765451">単行本</a></div></div>`
	client := serve(200, "", page)
	transport := client.http.Transport
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		const want = "k=%E7%AF%A0%E6%B5%A6%20%E7%9F%A5%E8%9E%BA&i=stripbooks&s=date-desc-rank"
		if req.URL.RawQuery != want {
			t.Errorf("raw query = %q, want %q", req.URL.RawQuery, want)
		}
		if req.Header.Get("Cookie") != "" || req.Header.Get("Authorization") != "" {
			t.Error("unexpected credentials sent")
		}
		return transport.RoundTrip(req)
	})
	hits, err := client.Search(context.Background(), "篠浦 知螺", "books")
	if err != nil || len(hits) != 3 {
		t.Fatalf("hits = %+v, error = %v", hits, err)
	}
	if hits[0].Format != "kindle" || hits[0].ReleaseDate != "2026-12-18" ||
		hits[0].PriceYen == nil || *hits[0].PriceYen != 773 ||
		hits[1].ASIN != "B0GT2KKGD7" || hits[1].Format != "paper" || hits[1].ReleaseDate != "" ||
		hits[2].ASIN != "4040765451" || hits[2].Format != "paper" {
		t.Fatalf("unexpected editions: %+v", hits)
	}
}

func TestSearchKeepsUnattributedPricesOffThePrimaryEdition(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0GT2KKGD7">
<h2>作品</h2><span data-csa-c-buying-option-type="KINDLE_ALC" data-csa-c-price-to-pay="773"></span>
<span data-csa-c-buying-option-type="KINDLE_ALC" data-csa-c-asin="B0HH8R286V" data-csa-c-price-to-pay="899"></span>
</div><div data-component-type="s-search-result" data-asin="B0HN1P7RV5"><h2>別の作品</h2>
<a href="/dp/B0HN1P7RV5">Kindle版</a>
<span data-csa-c-buying-option-type="KINDLE_ALC" data-csa-c-asin="B0HH8R286V" data-csa-c-price-to-pay="899"></span>
</div></div>`
	hits, err := serve(200, "", page).Search(t.Context(), "篠浦 知螺", "books")
	if err != nil || len(hits) != 2 || hits[0].ASIN != "B0GT2KKGD7" || hits[0].Format != "unknown" || hits[0].PriceYen != nil ||
		hits[1].ASIN != "B0HN1P7RV5" || hits[1].Format != "kindle" || hits[1].PriceYen != nil {
		t.Fatalf("hits=%+v error=%v", hits, err)
	}
}

func TestSearchPriceBlockDoesNotBorrowPaperPriceForKindle(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0HN1P7RV5">
<h2>作品</h2><div data-cy="price-recipe"><a href="/dp/B0HN1P7RV5">Kindle版</a>
<div data-csa-c-asin="B0GT2KKGD7"><a href="/dp/B0GT2KKGD7">コミック (紙)</a>
<span class="a-price"><span class="a-offscreen">￥814</span></span></div></div></div></div>`
	hits, err := serve(200, "", page).Search(t.Context(), "篠浦知螺", "books")
	if err != nil || len(hits) != 2 || hits[0].Format != "kindle" || hits[0].PriceYen != nil || hits[1].Format != "paper" {
		t.Fatalf("hits=%+v error=%v", hits, err)
	}
}

func TestSearchUsesPrimaryEditionAndRejectsPricesInForeignAncestors(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0GT2KKGD7">
<h2>作品A</h2><a href="/dp/B0HH8R286V">Kindle版</a></div>
<div data-component-type="s-search-result" data-asin="B0HH8R286V"><h2>作品B</h2>
<a href="/dp/B0HH8R286V">コミック (紙)</a></div>
<div data-component-type="s-search-result" data-asin="B0HN1P7RV5"><h2>作品C</h2><div data-csa-c-asin="B0GT2KKGD7">
<div data-cy="price-recipe"><a href="/dp/B0HN1P7RV5">Kindle版</a>
<span class="a-price"><span class="a-offscreen">￥814</span></span></div></div></div></div>`
	hits, err := serve(200, "", page).Search(t.Context(), "篠浦知螺", "books")
	if err != nil || len(hits) != 3 || hits[1].ASIN != "B0HH8R286V" || hits[1].Format != "paper" || hits[1].Title != "作品B" ||
		hits[2].ASIN != "B0HN1P7RV5" || hits[2].Format != "kindle" || hits[2].PriceYen != nil {
		t.Fatalf("hits=%+v error=%v", hits, err)
	}
}

func TestSearchDoesNotCopyAuthorsAcrossEditions(t *testing.T) {
	const kindle = `<div data-component-type="s-search-result" data-asin="B0HN1P7RV5"><h2>電子書籍</h2>
<a href="/dp/B0HN1P7RV5">Kindle版</a></div>`
	const paper = `<div data-component-type="s-search-result" data-asin="B0GT2KKGD7">
<div data-cy="title-recipe"><h2>紙書籍</h2><div class="a-row"><a class="a-size-base">別の作者</a></div></div>
<a href="/dp/B0HN1P7RV5">Kindle版</a></div>`
	for _, cards := range []string{kindle + paper, paper + kindle} {
		hits, err := serve(200, "", `<div class="s-main-slot">`+cards+`</div>`).Search(t.Context(), "対象作者", "books")
		if err != nil || len(hits) != 2 {
			t.Fatalf("hits=%+v error=%v", hits, err)
		}
		for _, hit := range hits {
			if hit.ASIN == "B0HN1P7RV5" && (hit.Title != "電子書籍" || len(hit.Authors) != 0) {
				t.Fatalf("unverified author attributed to Kindle: %+v", hit)
			}
		}
	}
}

func TestSearchSeparatesUnlinkedAuthorFromSeller(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0HN1P7RV5">
<div data-cy="title-recipe"><h2>絢爛たるグランドセーヌ 31</h2><div class="a-row">
<a href="/dp/B074CFL9LH"><span>全31巻中第31巻</span></a><span class="a-size-base a-color-secondary"> | </span>
<span class="a-size-base">Cuvie</span><span class="a-size-base a-color-secondary"> | </span>
<span class="a-size-base a-color-secondary">販売者:</span><a class="a-size-base">Amazon Services International LLC</a>
</div></div><div data-cy="price-recipe"><a class="a-text-bold" href="/dp/B0HN1P7RV5">Kindle版</a>
<span class="a-price"><span class="a-offscreen">￥792</span></span></div></div></div>`
	client := serve(200, "", page)
	transport := client.http.Transport
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		const want = "k=Cuvie%20(%2B%26)&i=digital-text&rh=n%3A2250738051&s=date-desc-rank"
		if req.URL.RawQuery != want {
			t.Errorf("raw query = %q, want %q", req.URL.RawQuery, want)
		}
		return transport.RoundTrip(req)
	})
	hits, err := client.Search(context.Background(), "Cuvie (+&)", "kindle")
	if err != nil || len(hits) != 1 || len(hits[0].Authors) != 1 || hits[0].Authors[0] != "Cuvie" ||
		hits[0].PriceYen == nil || *hits[0].PriceYen != 792 {
		t.Fatalf("hits = %+v, error = %v", hits, err)
	}
}

func TestSearchWithoutTitleWrapperKeepsMetadataAndPaidPrice(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0HN1P7RV5">
	<h2>作品</h2><div class="a-row"><span class="a-size-base">Cuvie</span></div>
	<span class="a-size-base a-color-secondary a-text-normal">2026/12/18</span>
	<span data-csa-c-buying-option-type="KINDLE_ALC" data-csa-c-asin="B0HN1P7RV5" data-csa-c-price-to-pay="0"></span>
	<div data-cy="price-recipe"><a href="/dp/B0HN1P7RV5">Kindle版</a>
	<span class="a-price"><span class="a-offscreen">￥792</span></span></div></div></div>`
	hits, err := serve(200, "", page).Search(t.Context(), "Cuvie", "kindle")
	if err != nil || len(hits) != 1 || !slices.Equal(hits[0].Authors, []string{"Cuvie"}) ||
		hits[0].ReleaseDate != "2026-12-18" || hits[0].PriceYen == nil || *hits[0].PriceYen != 792 {
		t.Fatalf("hits=%+v error=%v", hits, err)
	}
}

func TestBylineExtractsLongestKnownFormat(t *testing.T) {
	for label, want := range map[string]string{
		"単行本（ソフトカバー） 153ページ":                        "単行本（ソフトカバー）",
		"Kindle Edition 153ページ":                     "Kindle Edition",
		"unknown " + strings.Repeat("data ", 16000): "unknown " + strings.Repeat("data ", 16000),
	} {
		if got := bylineFormatLabel(label); got != want {
			t.Errorf("label length=%d got length=%d want length=%d", len(label), len(got), len(want))
		}
	}
}

func TestDuplicateSearchCardsPreferPurchasePriceOverZero(t *testing.T) {
	const card = `<div data-component-type="s-search-result" data-asin="B0HN1P7RV5"><h2>作品</h2>
<span data-csa-c-buying-option-type="KINDLE_ALC" data-csa-c-asin="B0HN1P7RV5" data-csa-c-price-to-pay="PRICE"></span></div>`
	page := `<div class="s-main-slot">` + strings.Replace(card, "PRICE", "0", 1) + strings.Replace(card, "PRICE", "792", 1) + "</div>"
	hits, err := serve(200, "", page).Search(t.Context(), "Cuvie", "kindle")
	if err != nil || len(hits) != 1 || hits[0].PriceYen == nil || *hits[0].PriceYen != 792 {
		t.Fatalf("hits=%+v error=%v", hits, err)
	}
}

func TestUnexpectedResponsesAreClassified(t *testing.T) {
	for _, row := range []struct {
		code, path, body string
		status           int
	}{
		{"age_verification", "/black-curtain/black-curtain", "<h1>年齢確認</h1>", 200},
		{"captcha", "", `<form action="/errors/validateCaptcha"></form>`, 503},
		{"unexpected_html_redirect", "", `<meta http-equiv="refresh" content="0; url=/s">`, 200},
		{"search_results_missing", "", "<h1>unexpected page</h1>", 200},
	} {
		t.Run(row.code, func(t *testing.T) {
			_, err := serve(row.status, row.path, row.body).Search(context.Background(), "Cuvie", "kindle")
			var classified responseError
			if !errors.As(err, &classified) || classified.code != row.code || classified.status != row.status {
				t.Fatalf("error = %v", err)
			}
		})
	}
	hits, err := serve(200, "", `<div id="search"><div class="s-no-results"></div></div>`).
		Search(context.Background(), "Cuvie", "kindle")
	if err != nil || hits == nil || len(hits) != 0 {
		t.Fatalf("empty results = %v, error = %v", hits, err)
	}
}

func TestSearchHonorsSamePageReloadWithAmazonSession(t *testing.T) {
	const page = `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0HN1P7RV5"><h2>新刊</h2></div></div>`
	client := serve(200, "", page)
	success := client.http.Transport
	calls := 0
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			short := serve(200, "", `<meta http-equiv="refresh" content="0">`)
			resp, err := short.http.Transport.RoundTrip(req)
			resp.Header.Set("Set-Cookie", "session-id=anonymous; Domain=.amazon.co.jp; Path=/; Secure")
			return resp, err
		}
		session, err := req.Cookie("session-id")
		if err != nil || session.Value != "anonymous" {
			t.Fatal("reload did not carry the Amazon session")
		}
		return success.RoundTrip(req)
	})
	hits, err := client.Search(t.Context(), "Cuvie", "kindle")
	if err != nil || calls != 2 || len(hits) != 1 || hits[0].ASIN != "B0HN1P7RV5" {
		t.Fatalf("calls=%d hits=%+v error=%v", calls, hits, err)
	}
}

const browserVerificationHTML = `<meta http-equiv="refresh" content="5;url=/s?k=Cuvie&amp;i=digital-text&amp;bm-verify=fixture"><noscript><iframe></iframe></noscript>`

func TestSearchRetriesOriginalURLAfterBrowserVerification(t *testing.T) {
	for _, row := range []struct {
		name       string
		mixed      bool
		wantResult bool
	}{
		{name: "recovers on last retry", wantResult: true},
		{name: "returns the restriction when retries are exhausted"},
		{name: "shares retry budget across verification and communication failures", mixed: true, wantResult: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			client := serve(200, "", browserVerificationHTML)
			verification := client.http.Transport
			success := serve(200, "", `<div class="s-main-slot"><div data-component-type="s-search-result" data-asin="B0HN1P7RV5"><h2>新刊</h2></div></div>`).http.Transport
			unavailable := serve(503, "", "<h1>Service unavailable</h1>").http.Transport
			var delays []time.Duration
			client.wait = func(_ context.Context, delay time.Duration) error {
				delays = append(delays, delay)
				return nil
			}
			calls := 0
			client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				const original = "https://www.amazon.co.jp/s?k=Cuvie&i=digital-text&rh=n%3A2250738051&s=date-desc-rank"
				if req.URL.String() != original {
					t.Fatalf("unexpected search URL: %s", req.URL)
				}
				switch {
				case row.mixed && calls == 2:
					return nil, context.DeadlineExceeded
				case row.mixed && calls == 3:
					return unavailable.RoundTrip(req)
				case calls == 4 && row.wantResult:
					return success.RoundTrip(req)
				default:
					return verification.RoundTrip(req)
				}
			})
			hits, err := client.Search(t.Context(), "Cuvie", "kindle")
			if calls != 4 || !slices.Equal(delays, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) {
				t.Fatalf("requests = %d, delays = %v", calls, delays)
			}
			if row.wantResult {
				if err != nil || len(hits) != 1 || hits[0].ASIN != "B0HN1P7RV5" {
					t.Fatalf("hits=%+v; error=%v", hits, err)
				}
				return
			}
			var response responseError
			if !errors.As(err, &response) || response.code != "browser_verification" || !AccessRestricted(err) {
				t.Fatalf("expected browser verification error, got %v", err)
			}
		})
	}
}

func TestProductRetriesReadFailuresAndHonorsRateLimitBeforeRecovering(t *testing.T) {
	const asin = "B08VW446VD"
	client := serve(200, "", `<link rel="canonical" href="/dp/`+asin+`"><h1 id="productTitle">作品</h1>`)
	success := client.http.Transport
	forbidden := serve(403, "", "<h1>Forbidden</h1>").http.Transport
	restricted := serve(429, "", "<h1>Rate limit</h1>").http.Transport
	var delays []time.Duration
	client.wait = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	calls := 0
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/dp/"+asin {
			t.Fatalf("unexpected product path: %s", req.URL.Path)
		}
		switch calls {
		case 1:
			resp, err := success.RoundTrip(req)
			resp.Body.Close()
			resp.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
			return resp, err
		case 2:
			resp, err := restricted.RoundTrip(req)
			resp.Header.Set("Retry-After", "8")
			return resp, err
		case 3:
			return forbidden.RoundTrip(req)
		default:
			return success.RoundTrip(req)
		}
	})
	p, err := client.Product(t.Context(), asin)
	if err != nil || p.ASIN != asin || calls != 4 || !slices.Equal(delays, []time.Duration{time.Second, 8 * time.Second, 4 * time.Second}) {
		t.Fatalf("product=%+v error=%v requests=%d delays=%v", p, err, calls, delays)
	}
}

func TestProductDoesNotRetryBeforeLongRetryAfter(t *testing.T) {
	for _, header := range []string{"3600", "9999999999999999999999999999999999", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)} {
		client := serve(429, "", "<h1>Rate limit</h1>")
		transport := client.http.Transport
		requests := 0
		client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
			requests++
			response, err := transport.RoundTrip(req)
			response.Header.Set("Retry-After", header)
			return response, err
		})
		client.wait = func(context.Context, time.Duration) error {
			t.Fatal("unexpected retry wait")
			return nil
		}
		_, err := client.Product(t.Context(), "B08VW446VD")
		var response responseError
		if requests != 1 || !errors.As(err, &response) || response.status != http.StatusTooManyRequests {
			t.Fatalf("Retry-After=%s requests=%d error=%v", header, requests, err)
		}
	}
}

func TestTruncatedRateLimitResponseStillStopsFurtherRequests(t *testing.T) {
	client := serve(http.StatusTooManyRequests, "", "")
	transport := client.http.Transport
	requests := 0
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		response, err := transport.RoundTrip(req)
		response.Body.Close()
		response.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		response.Header.Set("Retry-After", "60")
		return response, err
	})
	client.wait = func(context.Context, time.Duration) error {
		t.Fatal("unexpected retry wait")
		return nil
	}
	_, err := client.Product(t.Context(), "B08VW446VD")
	if requests != 1 || !AccessRestricted(err) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("requests=%d error=%v", requests, err)
	}
}

func TestSearchCancellationStopsBrowserVerificationRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := serve(200, "", browserVerificationHTML)
	transport := client.http.Transport
	calls := 0
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return transport.RoundTrip(req)
	})
	client.wait = func(ctx context.Context, delay time.Duration) error {
		cancel()
		return waitForRetry(ctx, delay)
	}
	_, err := client.Search(ctx, "Cuvie", "kindle")
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("requests=%d; error=%v", calls, err)
	}
}

func TestSearchReloadStopsAfterOneAttemptAndReportsRestrictedResponse(t *testing.T) {
	client := serve(200, "", `<meta http-equiv="refresh" content="0">`)
	initial := client.http.Transport
	restricted := serve(503, "", `<form action="/errors/validateCaptcha"></form>`).http.Transport
	calls := 0
	client.http.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return initial.RoundTrip(req)
		}
		return restricted.RoundTrip(req)
	})
	_, err := client.Search(t.Context(), "Cuvie", "kindle")
	if calls != 2 || !AccessRestricted(err) || !strings.Contains(err.Error(), "unexpected_html_redirect") {
		t.Fatalf("calls=%d error=%v", calls, err)
	}
}

func TestRedirectsStayOnHTTPSAmazonJapan(t *testing.T) {
	for _, address := range []string{"https://amazon.co.jp.evil.invalid", "http://www.amazon.co.jp", "https://www.amazon.co.jp:81"} {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkRedirect(&http.Request{URL: u}, nil); err == nil {
			t.Errorf("accepted redirect to %s", address)
		}
	}
}
