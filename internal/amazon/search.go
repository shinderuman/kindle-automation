package amazon

import (
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

type SearchHit struct {
	Edition
	Position    int      `json:"-"`
	Title       string   `json:"title"`
	Authors     []string `json:"authors"`
	ReleaseDate string   `json:"release_date,omitempty"`
	PriceYen    *int     `json:"price_yen"`
}

func parseSearch(doc *goquery.Document) ([]SearchHit, string) {
	const cardSelector = "[data-component-type='s-search-result'][data-asin]"
	results := doc.Find(".s-main-slot").First()
	hits := []SearchHit{}
	if results.Length() == 0 {
		if doc.Find("#search .s-no-results, #search [data-component-type='s-no-results']").Length() > 0 {
			return hits, ""
		}
		return nil, "search_results_missing"
	}
	seen := make(map[string]bool)
	results.Find(cardSelector).Each(func(index int, card *goquery.Selection) {
		hit, ok := parseSearchCard(card)
		if !ok || seen[hit.ASIN] {
			return
		}
		hit.Position = index + 1
		seen[hit.ASIN] = true
		hits = append(hits, hit)
	})
	if len(hits) == 0 && results.Find(".s-no-results, [data-component-type='s-no-results']").Length() == 0 {
		return nil, "search_results_unrecognized"
	}
	return hits, ""
}

func parseSearchCard(card *goquery.Selection) (SearchHit, bool) {
	asin, _ := card.Attr("data-asin")
	block := card.Find("[data-cy='title-recipe']").First()
	title := nodeText(block.Find("h2").First())
	if !ValidASIN(asin) || title == "" {
		return SearchHit{}, false
	}
	authors := searchAuthors(block)
	date := releaseDate(nodeText(block.Find(".a-size-base.a-color-secondary.a-text-normal").First()))
	hit := SearchHit{
		Edition: Edition{ASIN: asin, Format: unknownFormat},
		Title:   title, Authors: authors, ReleaseDate: date,
	}
	card.Find("a[href]").EachWithBreak(func(_ int, link *goquery.Selection) bool {
		label := nodeText(link)
		format := formatOf(label)
		href, _ := link.Attr("href")
		if format == unknownFormat || asinFromLink(href) != asin {
			return true
		}
		hit.Edition = Edition{ASIN: asin, Format: format, Label: label}
		return false
	})
	if hit.Format == kindleFormat {
		card.Find("a[aria-describedby='price-link'][href]").EachWithBreak(func(_ int, link *goquery.Selection) bool {
			href, _ := link.Attr("href")
			if asinFromLink(href) != asin {
				return true
			}
			hit.PriceYen = firstAmount(link.Find(".a-price:not(.a-text-price) > .a-offscreen"), exactYenPattern, false)
			return hit.PriceYen == nil
		})
	}
	return hit, true
}

func searchAuthors(block *goquery.Selection) []string {
	authors := []string{}
	block.Find(".a-row a.a-size-base, .a-row span.a-size-base").EachWithBreak(func(_ int, node *goquery.Selection) bool {
		value := nodeText(node)
		if strings.HasPrefix(value, "販売者") {
			return false
		}
		if node.HasClass("a-color-secondary") || releaseDate(value) != "" {
			return true
		}
		names, _, _ := strings.Cut(value, "|")
		for _, name := range strings.Split(names, "、") {
			name = strings.TrimSpace(name)
			if name != "" && !slices.Contains(authors, name) {
				authors = append(authors, name)
			}
		}
		return true
	})
	return authors
}
