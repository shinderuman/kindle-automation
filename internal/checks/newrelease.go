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
)

var (
	jst        = time.FixedZone("JST", 9*60*60)
	yearMonth  = regexp.MustCompile(`\d{4}年\d{1,2}月`)
	authorRole = regexp.MustCompile(`[（(][^)）]*[)）]`)
)

func (r *Runner) checkAuthor(ctx context.Context, author string, trackedAuthors []string, details map[string]amazon.Product) error {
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
			if scope == "kindle" && hit.Position > 10 || completed[hit.ASIN] {
				continue
			}
			confirmed, err := r.checkReleaseCandidate(ctx, author, trackedAuthors, hit, details)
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

func (r *Runner) checkReleaseCandidate(ctx context.Context, author string, trackedAuthors []string, hit amazon.SearchHit, details map[string]amazon.Product) (bool, error) {
	candidate, verified := details[hit.ASIN]
	if !verified && !hit.LinkedEdition {
		if r.excludesTitle(hit.Title) || len(hit.Authors) > 0 && !authorMatches(author, hit.Authors) {
			return false, nil
		}
		if hit.Format == "paper" {
			exists, err := r.paper.Exists(ctx, hit.ASIN)
			if err != nil || exists {
				return exists, err
			}
		}
	}
	if !verified && (r.isPaperConversion(hit.ASIN) || hit.LinkedEdition || hit.Format != "kindle" ||
		hit.ReleaseDate == "" || hit.PriceYen == nil || len(hit.Authors) == 0) {
		var err error
		candidate, err = r.catalog.Product(ctx, hit.ASIN)
		if err != nil {
			return false, err
		}
		details[hit.ASIN] = candidate
		verified = true
	}
	if !verified {
		candidate = amazon.Product{
			Edition: hit.Edition, Title: hit.Title, Authors: hit.Authors,
			ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen,
		}
	}
	if !authorMatches(author, candidate.Authors) || r.excludesTitle(candidate.Title) {
		return true, nil
	}
	if candidate.Format != "paper" && candidate.Format != "kindle" {
		return true, nil
	}
	price := book.UnknownPrice()
	if candidate.PriceYen != nil {
		if *candidate.PriceYen <= r.config.NewReleaseChecker.MinPrice {
			return false, nil
		}
		price = book.NewPrice(float64(*candidate.PriceYen))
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
	tracked := false
	for _, name := range trackedAuthors {
		if !authorMatches(name, candidate.Authors) {
			continue
		}
		_, exists, err := r.authors.ApplyLatestRelease(ctx, name, date, record.Title, book.CleanURL(record.URL))
		if err != nil {
			return false, err
		}
		tracked = tracked || exists
	}
	wasNotified, err := r.notified.ApplyRetentionAndExists(ctx, record.ASIN, now)
	if err != nil {
		return false, err
	}
	if !tracked || wasNotified || r.journal.state.Seen[record.ASIN] || !releaseDayJST(date).After(now) {
		return verified, nil
	}
	return true, r.saveCandidate(ctx, record, candidateWork{Kind: NewRelease, Author: author})
}

func (r *Runner) isPaperConversion(asin string) bool {
	if r.journal.state.Pending[asin].Kind == PaperToKindle {
		return true
	}
	for _, match := range r.journal.state.PaperMatches {
		if match.KindleASIN == asin {
			return true
		}
	}
	return false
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
