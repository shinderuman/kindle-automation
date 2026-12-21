package amazon

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

type Edition struct {
	ASIN   string `json:"asin"`
	Format string `json:"format"`
	Label  string `json:"format_label,omitempty"`
}

type Product struct {
	Edition
	Title        string    `json:"title"`
	Authors      []string  `json:"authors"`
	PriceYen     *int      `json:"price_yen"`
	PastPriceYen *int      `json:"past_price_yen"`
	Points       *int      `json:"points"`
	HasCoupon    bool      `json:"has_coupon"`
	Coupon       string    `json:"coupon,omitempty"`
	ReleaseDate  string    `json:"release_date,omitempty"`
	ISBN10       string    `json:"isbn10,omitempty"`
	ISBN13       string    `json:"isbn13,omitempty"`
	Editions     []Edition `json:"editions"`
}

const (
	unknownFormat = "unknown"
	kindleFormat  = "kindle"
	paperFormat   = "paper"
)

const priceASINSelector = "[data-csa-c-asin], [data-asin]"

func matchesPriceASIN(items *goquery.Selection, asin string) bool {
	matches := true
	items.EachWithBreak(func(_ int, item *goquery.Selection) bool {
		buyingASIN, _ := item.Attr("data-csa-c-asin")
		itemASIN, _ := item.Attr("data-asin")
		matches = (buyingASIN == "" || buyingASIN == asin) && (itemASIN == "" || itemASIN == asin)
		return matches
	})
	return matches
}

var (
	asinPattern     = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	formatInByline  = regexp.MustCompile(`形式\s*[:：]\s*(.+)$`)
	yenPattern      = regexp.MustCompile(`[¥￥]\s*([0-9]+(?:,[0-9]{3})*)(?:\.0+)?(?:[^0-9,.]|$)`)
	exactYenPattern = regexp.MustCompile(`^[¥￥]\s*([0-9]+(?:,[0-9]{3})*)(?:\.0+)?$`)
	pastYenPattern  = regexp.MustCompile(`^過去価格:\s*[¥￥]\s*([0-9]+(?:,[0-9]{3})*)$`)
	purchasePattern = regexp.MustCompile(`[¥￥]\s*([0-9]+(?:,[0-9]{3})*)\s*で購入`)
	pointPattern    = regexp.MustCompile(`(?i)([0-9]+(?:,[0-9]{3})*)\s*(?:pt|ポイント)`)
	isbn10Pattern   = regexp.MustCompile(`\b(?:[0-9]-?){9}[0-9X]\b`)
	isbn13Pattern   = regexp.MustCompile(`\b97[89](?:-?[0-9]){10}\b`)
)

func ValidASIN(asin string) bool {
	return asinPattern.MatchString(asin)
}

func asinFromLink(href string) string {
	return book.AmazonBookASIN(href)
}

func nodeText(s *goquery.Selection) string {
	return strings.Join(strings.Fields(s.Text()), " ")
}

func texts(s *goquery.Selection) []string {
	values := []string{}
	s.Each(func(_ int, node *goquery.Selection) {
		if value := nodeText(node); value != "" && !slices.Contains(values, value) {
			values = append(values, value)
		}
	})
	return values
}

func formatOf(label string) string {
	lower := normalizeFormatLabel(label)
	switch {
	case strings.HasPrefix(lower, "kindle版"), lower == "kindle", lower == "kindle edition", lower == "電子書籍":
		return kindleFormat
	case strings.Contains(lower, "(紙)"):
		return paperFormat
	}
	return compactFormatOf(strings.ReplaceAll(lower, " ", ""))
}

var formatParentheses = strings.NewReplacer("（", "(", "）", ")")

func normalizeFormatLabel(label string) string {
	return strings.ToLower(formatParentheses.Replace(label))
}

func compactFormatOf(label string) string {
	switch label {
	case "紙書籍", "コミック", "単行本", "単行本(ソフトカバー)",
		"文庫", "新書", "雑誌", "大型本", "ムック", "ペーパーバック", "ハードカバー",
		"paperback", "hardcover":
		return paperFormat
	case "audible", "オーディオブック", "cd", "dvd":
		return "other"
	default:
		return unknownFormat
	}
}

func firstAmount(s *goquery.Selection, pattern *regexp.Regexp, positiveOnly bool) *int {
	var amount *int
	s.EachWithBreak(func(_ int, node *goquery.Selection) bool {
		value := matchAmount(pattern, nodeText(node))
		if value == nil {
			label, _ := node.Attr("aria-label")
			value = matchAmount(pattern, strings.TrimSpace(label))
		}
		if value == nil || (positiveOnly && *value == 0) {
			return true
		}
		amount = value
		return false
	})
	return amount
}

func matchAmount(pattern *regexp.Regexp, value string) *int {
	match := pattern.FindStringSubmatch(value)
	if match == nil {
		return nil
	}
	n, err := strconv.Atoi(strings.ReplaceAll(match[1], ",", ""))
	if err != nil {
		return nil
	}
	return &n
}

func releaseDate(value string) string {
	date, err := book.ParseReleaseDate(value)
	if err != nil {
		return ""
	}
	return date.Format(time.DateOnly)
}

func parseProduct(doc *goquery.Document) Product {
	asin := ""
	canonical, _ := doc.Find("link[rel='canonical']").First().Attr("href")
	if asin = asinFromLink(canonical); asin == "" {
		doc.Find("#ASIN, input[name='ASIN']").EachWithBreak(func(_ int, input *goquery.Selection) bool {
			if id, _ := input.Attr("value"); ValidASIN(id) {
				asin = id
			}
			return asin == ""
		})
	}
	byline := doc.Find("#bylineInfo")
	authors := texts(byline.Find(".author a, a.contributorNameID"))
	if len(authors) == 0 {
		authors = texts(byline.Find("a"))
	}
	edition, editions := productEditions(doc, asin)
	if edition.Format == unknownFormat {
		if match := formatInByline.FindStringSubmatch(bylineText(byline)); match != nil {
			edition.Label = bylineFormatLabel(match[1])
			edition.Format = formatOf(edition.Label)
		}
	}
	for i := range editions {
		if editions[i].ASIN == asin {
			editions[i] = edition
		}
	}
	p := Product{
		Edition: edition, Editions: editions,
		Title: nodeText(doc.Find("#productTitle").First()), Authors: authors,
		ReleaseDate: releaseDate(detailValue(doc, "#rpi-attribute-book_details-publication_date", "発売日")),
		ISBN10:      strings.ReplaceAll(isbn10Pattern.FindString(detailValue(doc, "#rpi-attribute-book_details-isbn10", "ISBN-10")), "-", ""),
		ISBN13:      strings.ReplaceAll(isbn13Pattern.FindString(detailValue(doc, "#rpi-attribute-book_details-isbn13", "ISBN-13")), "-", ""),
	}
	p.Coupon = nodeText(doc.Find("#combinedBuyBox .ct-coupon-tile .ct-coupon-tile-price-content").First())
	p.HasCoupon = p.Coupon != ""
	if !p.HasCoupon {
		coupon := doc.Find(".couponLabelText").First()
		p.Coupon = directText(coupon)
		p.HasCoupon = coupon.Length() > 0 ||
			strings.Contains(nodeText(doc.Find("i.a-icon-addon.newCouponBadge")), "クーポン")
	}
	switch edition.Format {
	case kindleFormat:
		p.PriceYen = kindlePurchasePrice(doc, asin)
		p.PastPriceYen = firstProductOfferAmount(doc.Find("#kindleALCAccordion_desktop_price_content .apex-basisprice-offscreen-label"), asin, pastYenPattern, true)
		for _, selector := range []string{
			"#Ebooks-desktop-KINDLE_ALC-prices #aip-buybox-display-text, #Ebooks-desktop-KINDLE_ALC-prices-loyaltyPoints, #Ebooks-mobile-KINDLE_ALC-prices-loyaltyPoints",
			"#tmm-grid-swatch-KINDLE .slot-buyingPoints",
		} {
			if p.Points = firstProductOfferAmount(doc.Find(selector), asin, pointPattern, false); p.Points != nil {
				break
			}
		}
	case paperFormat:
		p.PriceYen = paperPurchasePrice(doc, asin)
	}
	return p
}

func bylineText(byline *goquery.Selection) string {
	var words []string
	for _, root := range byline.Nodes {
		for node := range root.Descendants() {
			if node.Type == html.TextNode {
				words = append(words, strings.Fields(node.Data)...)
			}
		}
	}
	return strings.Join(words, " ")
}

func bylineFormatLabel(label string) string {
	if formatOf(label) != unknownFormat {
		return label
	}
	var compact strings.Builder
	var offset, match int
	for word := range strings.SplitSeq(label, " ") {
		compact.WriteString(normalizeFormatLabel(word))
		if compact.Len() > len("単行本(ソフトカバー)") {
			break
		}
		offset += len(word)
		candidate := compact.String()
		if compactFormatOf(candidate) != unknownFormat || candidate == "kindle" || candidate == "電子書籍" ||
			candidate == "kindleedition" && strings.EqualFold(label[:offset], "kindle edition") {
			match = offset
		}
		offset++
	}
	if match > 0 {
		return label[:match]
	}
	return label
}

func productEditions(doc *goquery.Document, asin string) (Edition, []Edition) {
	current := Edition{ASIN: asin, Format: unknownFormat}
	editions := []Edition{}
	const selector = "#inline-twister-expander-content-media_format li[data-asin], #inline-twister-singleton-header-media_format, #tmmSwatches .swatchElement, #mediaMatrixGridAODPopoverEntries .mm-grid-aod-popover-format-entry"
	doc.Find(selector).Each(func(_ int, swatch *goquery.Selection) {
		if unavailable, _ := swatch.Attr("data-initiallyunavailable"); unavailable == "true" {
			return
		}
		id := swatchASIN(swatch, asin)
		label := nodeText(swatch.Find(".swatch-title-text, #inline-twister-expanded-dimension-text-media_format, .slot-title").First())
		if swatch.HasClass("mm-grid-aod-popover-format-entry") {
			label = directText(swatch)
		}
		format := formatOf(label)
		if id == "" || format == unknownFormat {
			return
		}
		edition := Edition{ASIN: id, Format: format, Label: label}
		if id == asin {
			current = edition
		}
		if !slices.ContainsFunc(editions, func(e Edition) bool { return e.ASIN == id }) {
			editions = append(editions, edition)
		}
	})
	return current, editions
}

func swatchASIN(swatch *goquery.Selection, primaryASIN string) string {
	if id, _ := swatch.Attr("data-asin"); ValidASIN(id) {
		return id
	}
	if swatch.Is("#inline-twister-singleton-header-media_format") {
		return primaryASIN
	}
	if raw, ok := swatch.Parent().Attr("data-show-all-offers-display"); ok {
		var offer struct{ ASIN string }
		if json.Unmarshal([]byte(raw), &offer) == nil && ValidASIN(offer.ASIN) {
			return offer.ASIN
		}
	}
	link := swatch.Find("a.a-button-text").First()
	if checked, _ := link.Attr("aria-checked"); checked == "true" {
		return primaryASIN
	}
	href, _ := link.Attr("href")
	return asinFromLink(href)
}

func kindlePurchasePrice(doc *goquery.Document, asin string) *int {
	if price := firstProductOfferAmount(doc.Find("#combinedBuyBox #KindleALCLegacy_feature_div .a-expander-prompt"), asin, purchasePattern, true); price != nil {
		return price
	}
	if price := firstProductOfferAmount(doc.Find("#combinedBuyBox .apex-pricetopay-accessibility-label"), asin, yenPattern, true); price != nil {
		return price
	}
	if price := firstProductOfferAmount(doc.Find("#tmm-grid-swatch-KINDLE .slot-extraMessage"), asin, purchasePattern, true); price != nil {
		return price
	}
	return firstProductOfferAmount(doc.Find("#tmm-grid-swatch-KINDLE .slot-price, #kindle-price"), asin, exactYenPattern, true)
}

func firstProductOfferAmount(nodes *goquery.Selection, asin string, pattern *regexp.Regexp, positiveOnly bool) *int {
	var amount *int
	nodes.EachWithBreak(func(_ int, node *goquery.Selection) bool {
		if !matchesPriceASIN(node.AddSelection(node.ParentsFiltered(priceASINSelector)), asin) {
			return true
		}
		if link, _ := node.Closest("a[href]").Attr("href"); foreignOfferLink(link, asin) {
			return true
		}
		if swatch := node.Closest("#tmm-grid-swatch-KINDLE"); swatch.Length() > 0 {
			owner := swatchASIN(swatch, asin)
			if owner != "" && owner != asin {
				return true
			}
			if owner == "" && swatchLinksOnlyToOtherEditions(swatch, asin) {
				return true
			}
		}
		foreign := func(_ int, child *goquery.Selection) bool {
			link, _ := child.Attr("href")
			return !matchesPriceASIN(child, asin) || foreignOfferLink(link, asin)
		}
		const offerOwners = priceASINSelector + ", a[href]"
		if node.Find(offerOwners).FilterFunction(foreign).Length() > 0 {
			node = node.Clone()
			node.Find(offerOwners).FilterFunction(foreign).Remove()
		}
		amount = firstAmount(node, pattern, positiveOnly)
		return amount == nil
	})
	return amount
}

func swatchLinksOnlyToOtherEditions(swatch *goquery.Selection, asin string) bool {
	var own, foreign bool
	swatch.Find("a[href]").EachWithBreak(func(_ int, link *goquery.Selection) bool {
		href, _ := link.Attr("href")
		id := asinFromLink(href)
		own = own || id == asin
		foreign = foreign || id != "" && id != asin
		return !own
	})
	return foreign && !own
}

func foreignOfferLink(link, asin string) bool {
	id := asinFromLink(link)
	return id != "" && id != asin
}

func paperPurchasePrice(doc *goquery.Document, asin string) *int {
	box := doc.Find("#corePriceDisplay_desktop_feature_div")
	if price := firstAmount(box.Find("#apex-pricetopay-accessibility-label, .apex-pricetopay-accessibility-label"), yenPattern, true); price != nil {
		return price
	}
	if price := firstAmount(box.Find(".a-price:not(.a-text-price) .a-offscreen"), exactYenPattern, true); price != nil {
		return price
	}
	swatch := doc.Find("#tmmSwatches .swatchElement").FilterFunction(func(_ int, s *goquery.Selection) bool {
		return swatchASIN(s, asin) == asin
	}).First()
	return firstAmount(swatch.Find(".slot-price > span[aria-label], .slot-price"), exactYenPattern, true)
}

func detailValue(doc *goquery.Document, selector, label string) string {
	if value := nodeText(doc.Find(selector).First()); value != "" {
		return value
	}
	return nodeText(doc.Find("#detailBullets_feature_div li").FilterFunction(func(_ int, row *goquery.Selection) bool {
		return strings.HasPrefix(nodeText(row.Find(".a-text-bold").First()), label)
	}).First())
}

func directText(s *goquery.Selection) string {
	if s.Length() == 0 {
		return ""
	}
	for child := s.Get(0).FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.TextNode {
			if text := strings.TrimSpace(child.Data); text != "" {
				return text
			}
		}
	}
	return ""
}
