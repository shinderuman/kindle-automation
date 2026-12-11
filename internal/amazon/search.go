package amazon

import (
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

type SearchHit struct {
	Edition
	Position      int      `json:"-"`
	LinkedEdition bool     `json:"-"`
	Title         string   `json:"title"`
	Authors       []string `json:"authors"`
	ReleaseDate   string   `json:"release_date,omitempty"`
	PriceYen      *int     `json:"price_yen"`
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
	seen := make(map[string]int)
	primary := make(map[string]bool)
	results.Find(cardSelector).Each(func(index int, card *goquery.Selection) {
		for edition, hit := range parseSearchCard(card) {
			isPrimary := edition == 0
			hit.Position = index + 1
			if index, ok := seen[hit.ASIN]; ok {
				existing := &hits[index]
				if primary[hit.ASIN] && !isPrimary {
					continue
				}
				if isPrimary && !primary[hit.ASIN] {
					if hit.Format == unknownFormat {
						hit.Edition = existing.Edition
					}
					hit.Position = existing.Position
					*existing = hit
					primary[hit.ASIN] = true
					continue
				}
				if existing.Format == unknownFormat && hit.Format != unknownFormat {
					existing.Edition = hit.Edition
				}
				if existing.Format == hit.Format && hit.PriceYen != nil &&
					(existing.PriceYen == nil || *existing.PriceYen == 0 && *hit.PriceYen > 0) {
					existing.PriceYen = hit.PriceYen
				}
				if existing.ReleaseDate == "" {
					existing.ReleaseDate = hit.ReleaseDate
				}
				if len(existing.Authors) == 0 {
					existing.Authors = hit.Authors
				}
				continue
			}
			seen[hit.ASIN] = len(hits)
			primary[hit.ASIN] = isPrimary
			hits = append(hits, hit)
		}
	})
	if len(hits) == 0 && results.Find(".s-no-results, [data-component-type='s-no-results']").Length() == 0 {
		return nil, "search_results_unrecognized"
	}
	return hits, ""
}

func parseSearchCard(card *goquery.Selection) []SearchHit {
	asin, _ := card.Attr("data-asin")
	block := card.Find("[data-cy='title-recipe'], .s-title-instructions-style").First()
	if block.Length() == 0 {
		block = card
	}
	heading := block.Find("h2").First()
	if heading.Length() == 0 {
		heading = card.Find("h2").First()
	}
	title := nodeText(heading)
	if !ValidASIN(asin) || title == "" {
		return nil
	}
	authors := searchAuthors(block)
	date := releaseDate(nodeText(block.Find(".a-size-base.a-color-secondary.a-text-normal").First()))
	hits := []SearchHit{{
		Edition: Edition{ASIN: asin, Format: unknownFormat},
		Title:   title, Authors: authors, ReleaseDate: date,
	}}
	seen := map[string]bool{asin: true}
	card.Find("a[href]").Each(func(_ int, link *goquery.Selection) {
		label := nodeText(link)
		format := formatOf(label)
		if format == unknownFormat {
			return
		}
		href, _ := link.Attr("href")
		id := asinFromLink(href)
		if id == "" {
			return
		}
		edition := Edition{ASIN: id, Format: format, Label: label}
		if id == asin {
			hits[0].Edition = edition
		} else if !seen[id] {
			seen[id] = true
			hits = append(hits, SearchHit{Edition: edition, Title: title, LinkedEdition: true})
		}
	})
	const buyingOption = "[data-csa-c-buying-option-type='KINDLE_ALC']"
	var zeroPrice *int
	usePrice := func(price *int) bool {
		if price == nil {
			return true
		}
		if *price == 0 {
			zeroPrice = price
			return true
		}
		hits[0].PriceYen = price
		return false
	}
	card.Find(buyingOption).EachWithBreak(func(_ int, option *goquery.Selection) bool {
		optionASIN, _ := option.Attr("data-csa-c-asin")
		if optionASIN != asin || !matchesPriceASIN(option.AddSelection(option.ParentsFiltered(priceASINSelector)), asin) {
			return true
		}
		if hits[0].Format == unknownFormat {
			hits[0].Format = kindleFormat
		}
		if hits[0].Format == kindleFormat {
			price, _ := option.Attr("data-csa-c-price-to-pay")
			return usePrice(matchAmount(amountPattern, price))
		}
		return true
	})
	if hits[0].Format == kindleFormat && hits[0].PriceYen == nil {
		card.Find("[data-cy='price-recipe'], .puis-price-instructions-style").EachWithBreak(func(_ int, priceBlock *goquery.Selection) bool {
			return usePrice(linkedKindlePrice(priceBlock, asin))
		})
		if hits[0].PriceYen == nil {
			hits[0].PriceYen = zeroPrice
		}
	}
	return hits
}

func linkedKindlePrice(block *goquery.Selection, asin string) *int {
	prices := block.Find(".a-price:not(.a-text-price)")
	if prices.Length() != 1 {
		return nil
	}
	label := prices.PrevFiltered("a[href]")
	href, _ := label.Attr("href")
	if asinFromLink(href) != asin || formatOf(nodeText(label)) != kindleFormat {
		return nil
	}
	matches := true
	block.Find("a[href]").EachWithBreak(func(_ int, link *goquery.Selection) bool {
		href, _ := link.Attr("href")
		id := asinFromLink(href)
		matches = id == "" || id == asin
		return matches
	})
	if !matches {
		return nil
	}
	if !matchesPriceASIN(block.Find(priceASINSelector).AddSelection(block).AddSelection(block.ParentsFiltered(priceASINSelector)), asin) {
		return nil
	}
	return firstAmount(prices.Find(".a-offscreen"), exactYenPattern, true)
}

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
