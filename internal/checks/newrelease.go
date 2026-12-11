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

func (r *Runner) checkAuthor(ctx context.Context, author string) error {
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
			if hit.Position > 10 || completed[hit.ASIN] || !hit.LinkedEdition &&
				(r.excludesTitle(hit.Title) || len(hit.Authors) > 0 && !authorMatches(author, hit.Authors)) {
				continue
			}
			if err := r.checkReleaseCandidate(ctx, author, hit); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", hit.ASIN, err))
				if amazon.AccessRestricted(err) {
					return errors.Join(failures...)
				}
				continue
			}
			completed[hit.ASIN] = true
		}
	}
	return errors.Join(failures...)
}

func (r *Runner) checkReleaseCandidate(ctx context.Context, author string, hit amazon.SearchHit) error {
	if hit.Format == "paper" && !hit.LinkedEdition {
		exists, err := r.paper.Exists(ctx, hit.ASIN)
		if err != nil || exists {
			return err
		}
	}
	candidate := amazon.Product{
		Edition: hit.Edition, Title: hit.Title, Authors: hit.Authors,
		ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen,
	}
	if hit.LinkedEdition || hit.Format != "kindle" || hit.ReleaseDate == "" || hit.PriceYen == nil || len(hit.Authors) == 0 {
		var err error
		candidate, err = r.catalog.Product(ctx, hit.ASIN)
		if err != nil {
			return err
		}
	}
	if !authorMatches(author, candidate.Authors) || r.excludesTitle(candidate.Title) {
		return nil
	}
	if candidate.Format != "paper" && candidate.Format != "kindle" {
		return nil
	}
	price := book.UnknownPrice()
	if candidate.PriceYen != nil {
		if *candidate.PriceYen <= r.config.NewReleaseChecker.MinPrice {
			return nil
		}
		price = book.NewPrice(float64(*candidate.PriceYen))
	}
	if candidate.Format == "kindle" && !price.Valid() {
		return fmt.Errorf("purchase price unavailable for Kindle edition")
	}
	date, err := time.Parse(time.DateOnly, candidate.ReleaseDate)
	if err != nil {
		return fmt.Errorf("release date unavailable")
	}
	now := r.now()
	record := r.bookRecord(candidate, date, price, now)
	if candidate.Format == "paper" {
		year, month, day := now.In(jst).Date()
		cutoff := time.Date(year, month, day, 0, 0, 0, 0, jst).AddDate(0, 0, -7)
		year, month, day = date.In(jst).Date()
		releaseDay := time.Date(year, month, day, 0, 0, 0, 0, jst)
		if !releaseDay.After(cutoff) {
			return nil
		}
		_, err := r.paper.InsertIfMissing(ctx, record)
		return err
	}
	wasNotified, err := r.notified.ApplyRetentionAndExists(ctx, record.ASIN, now)
	if err != nil {
		return err
	}
	if wasNotified && !r.journal.state.Seen[record.ASIN] {
		if _, pending := r.journal.state.Pending[record.ASIN]; !pending {
			if err := r.journal.update(func(state *candidateState) { state.Seen[record.ASIN] = true }); err != nil {
				return err
			}
		}
	}
	if wasNotified || r.journal.state.Seen[record.ASIN] || !date.After(now) {
		_, _, err := r.authors.ApplyLatestRelease(ctx, author, date, record.Title, book.CleanURL(record.URL))
		return err
	}
	exists, err := r.upcoming.Exists(ctx, record.ASIN)
	if err != nil {
		return err
	}
	return r.startCandidate(ctx, candidateWork{Kind: NewRelease, Kindle: storage.BookRecord{Book: record}, Author: author, UpcomingSaved: exists, Notify: !exists})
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
