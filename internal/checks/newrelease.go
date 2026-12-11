package checks

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

var (
	jst        = time.FixedZone("JST", 9*60*60)
	yearMonth  = regexp.MustCompile(`\d{4}年\d{1,2}月`)
	authorRole = regexp.MustCompile(`[（(][^)）]*[)）]`)
)

func (r *Runner) checkAuthor(ctx context.Context, author string, trackedAuthors []string, excludedProducts map[string]bool) error {
	var failures []error
	completed := make(map[string]bool)
	for _, scope := range []string{"kindle", "books"} {
		hits, err := r.catalog.Search(ctx, author, scope)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s search: %w", scope, err))
			if amazon.AccessRestricted(err) {
				break
			}
			continue
		}
		for _, hit := range hits {
			if ctx.Err() != nil {
				return errors.Join(append(failures, ctx.Err())...)
			}
			if scope == "kindle" && hit.Position > 10 || completed[hit.ASIN] || excludedProducts[hit.ASIN] {
				continue
			}
			if !hit.LinkedEdition && (r.excludesTitle(hit.Title) || len(hit.Authors) > 0 && !authorMatches(author, hit.Authors)) &&
				!r.hasConfirmedContributor(hit.ASIN, author) {
				continue
			}
			confirmed, err := r.checkReleaseCandidate(ctx, author, trackedAuthors, hit, excludedProducts)
			if err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", hit.ASIN, err))
				if amazon.AccessRestricted(err) {
					return errors.Join(failures...)
				}
				continue
			}
			completed[hit.ASIN] = confirmed
		}
	}
	return errors.Join(failures...)
}

func (r *Runner) hasConfirmedContributor(asin, author string) bool {
	pending, exists := r.journal.state.Pending[asin]
	return exists && pending.AuthorRelease != nil && pending.AuthorRelease.FromProduct &&
		authorMatches(author, pending.AuthorRelease.Contributors)
}

func (r *Runner) checkReleaseCandidate(ctx context.Context, author string, trackedAuthors []string, hit amazon.SearchHit, excludedProducts map[string]bool) (bool, error) {
	if hit.Format == "paper" && !hit.LinkedEdition {
		exists, err := r.paper.Exists(ctx, hit.ASIN)
		if err != nil || exists {
			return exists, err
		}
	}
	candidate := amazon.Product{
		Edition: hit.Edition, Title: hit.Title, Authors: hit.Authors,
		ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen,
	}
	needsProduct := hit.LinkedEdition || hit.Format != "kindle" || hit.ReleaseDate == "" || hit.PriceYen == nil || len(hit.Authors) == 0
	existing, hasPending := r.journal.state.Pending[hit.ASIN]
	if hasPending && existing.needsAuthorProduct() {
		needsProduct = true
	}
	var verified *candidateAuthorRelease
	fetchedProduct := false
	if !hit.LinkedEdition && hit.Format == "kindle" && hit.PriceYen != nil && r.hasConfirmedContributor(hit.ASIN, author) {
		verified = existing.AuthorRelease
		candidate.Title, candidate.Authors = verified.Title, verified.Contributors
		candidate.ReleaseDate = verified.Date.In(jst).Format(time.DateOnly)
	} else if needsProduct {
		var err error
		candidate, err = r.catalog.Product(ctx, hit.ASIN)
		if err != nil {
			return false, err
		}
		fetchedProduct = true
	}
	if r.excludesTitle(candidate.Title) {
		if fetchedProduct && candidate.Format == "kindle" && candidate.Title != "" {
			excludedProducts[hit.ASIN] = true
			if existing.canRefreshUpcoming() {
				return true, r.finishStaleCandidate(ctx, existing)
			}
		}
		return fetchedProduct, nil
	}
	if !authorMatches(author, candidate.Authors) {
		return fetchedProduct, nil
	}
	if candidate.Format != "paper" && candidate.Format != "kindle" {
		return fetchedProduct, nil
	}
	price := book.UnknownPrice()
	priceTooLow := false
	if candidate.PriceYen != nil {
		priceTooLow = *candidate.PriceYen <= r.config.NewReleaseChecker.MinPrice
		if priceTooLow && !(fetchedProduct && candidate.Format == "kindle" && existing.canRefreshUpcoming()) {
			return false, nil
		}
		price = book.NewPrice(float64(*candidate.PriceYen))
	}
	if verified != nil && existing.canRefreshUpcoming() && r.belowNewReleaseMinimum(*verified) {
		return false, nil
	}
	if candidate.Format == "kindle" && !price.Valid() {
		return false, fmt.Errorf("purchase price unavailable for Kindle edition")
	}
	date, err := time.Parse(time.DateOnly, candidate.ReleaseDate)
	if err != nil {
		return false, fmt.Errorf("release date unavailable")
	}
	now := r.now()
	record := r.bookRecord(candidate, date, price, now)
	if candidate.Format == "paper" {
		cutoff := releaseDayJST(now).AddDate(0, 0, -7)
		if !releaseDayJST(date).After(cutoff) {
			return true, nil
		}
		_, err := r.paper.InsertIfMissing(ctx, record)
		return true, err
	}
	pending := candidateWork{Kind: NewRelease, Kindle: storage.BookRecord{Book: record}, Author: author}
	if verified != nil {
		pending.AuthorRelease = verified
	} else if fetchedProduct {
		pending.AuthorRelease = productAuthorRelease(record, candidate.Authors, candidate.PriceYen)
	}
	for _, other := range trackedAuthors {
		if other != author && authorMatches(other, candidate.Authors) {
			pending.Coauthors = append(pending.Coauthors, other)
		}
	}
	if _, exists := r.journal.state.Pending[record.ASIN]; exists {
		return !priceTooLow, r.startCandidate(ctx, pending, excludedProducts, fetchedProduct)
	}
	wasNotified, err := r.notified.ApplyRetentionAndExists(ctx, record.ASIN, now)
	if err != nil {
		return false, err
	}
	if wasNotified && !r.journal.state.Seen[record.ASIN] {
		if err := r.journal.update(func(state *candidateState) { state.Seen[record.ASIN] = true }); err != nil {
			return false, err
		}
	}
	if wasNotified || r.journal.state.Seen[record.ASIN] || !releaseDayJST(date).After(now) {
		_, err := r.applyCandidateAuthors(ctx, &pending)
		return true, err
	}
	exists, err := r.upcoming.Exists(ctx, record.ASIN)
	if err != nil {
		return false, err
	}
	pending.UpcomingSaved, pending.Notify = exists, !exists
	return true, r.startCandidate(ctx, pending, excludedProducts, fetchedProduct)
}

func releaseDayJST(date time.Time) time.Time {
	year, month, day := date.In(jst).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, jst)
}

func (r *Runner) bookRecord(product amazon.Product, release time.Time, price book.Price, now time.Time) book.KindleBook {
	productURL := "https://www.amazon.co.jp/dp/" + product.ASIN
	if r.tag != "" {
		productURL += "?" + url.Values{"tag": {r.tag}}.Encode()
	}
	return book.KindleBook{
		ASIN: product.ASIN, Title: product.Title, ReleaseDate: release, CreatedAt: now,
		CurrentPrice: price, MaxPrice: price,
		URL: productURL,
	}
}

func (r *Runner) excludesTitle(title string) bool {
	if title == "" || yearMonth.MatchString(title) {
		return true
	}
	for _, keyword := range r.keywords {
		if keyword != "" && strings.Contains(title, keyword) {
			return true
		}
	}
	return false
}

func authorMatches(author string, contributors []string) bool {
	normalize := func(name string) string {
		mapped := strings.Map(func(r rune) rune {
			switch {
			case r == ' ' || r == '　':
				return -1
			case r >= '！' && r <= '～':
				return r - 0xFEE0
			default:
				return r
			}
		}, authorRole.ReplaceAllString(name, ""))
		return strings.TrimSpace(mapped)
	}
	name := normalize(author)
	for _, contributor := range contributors {
		if name != "" && name == normalize(contributor) {
			return true
		}
	}
	return false
}
