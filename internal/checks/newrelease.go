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

func (r *Runner) checkAuthor(ctx context.Context, author string, trackedAuthors []book.Author, details map[string]amazon.Product) error {
	hits, err := r.catalog.Search(ctx, author)
	if err != nil {
		return err
	}
	var failures []error
	for _, hit := range hits {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if hit.Position > 10 || hit.Format != "kindle" {
			continue
		}
		if err := r.checkReleaseCandidate(ctx, author, trackedAuthors, hit, details); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", hit.ASIN, err))
			if amazon.AccessRestricted(err) {
				return errors.Join(failures...)
			}
		}
	}
	return errors.Join(failures...)
}

func (r *Runner) checkReleaseCandidate(ctx context.Context, author string, trackedAuthors []book.Author, hit amazon.SearchHit, details map[string]amazon.Product) error {
	candidate, verified := details[hit.ASIN]
	now := r.now()
	if !verified {
		if r.excludesTitle(hit.Title) || !authorMatches(author, hit.Authors) {
			return nil
		}
		if hit.PriceYen != nil && *hit.PriceYen <= r.config.NewReleaseChecker.MinPrice {
			return nil
		}
		if date, err := time.Parse(time.DateOnly, hit.ReleaseDate); err == nil && !releaseDayJST(date).After(now) {
			newer := false
			for _, tracked := range trackedAuthors {
				if authorMatches(tracked.Name, hit.Authors) && releaseDayJST(date).After(releaseDayJST(tracked.LatestReleaseDate)) {
					newer = true
					break
				}
			}
			if !newer {
				return nil
			}
		}
		var err error
		candidate, err = r.catalog.Product(ctx, hit.ASIN)
		if errors.Is(err, amazon.ErrSeriesPage) {
			r.logger.Info("series_page", "asin", hit.ASIN)
			return nil
		}
		if err != nil {
			return err
		}
		details[hit.ASIN] = candidate
	}
	if candidate.Format != "kindle" || !authorMatches(author, candidate.Authors) || r.excludesTitle(candidate.Title) {
		return nil
	}
	if candidate.PriceYen == nil {
		return fmt.Errorf("purchase price unavailable for Kindle edition")
	}
	if *candidate.PriceYen <= r.config.NewReleaseChecker.MinPrice {
		return nil
	}
	price := book.NewPrice(float64(*candidate.PriceYen))
	date, err := time.Parse(time.DateOnly, candidate.ReleaseDate)
	if err != nil {
		return fmt.Errorf("release date unavailable")
	}
	record := r.bookRecord(candidate, date, price, now)
	var tracked []string
	for i, trackedAuthor := range trackedAuthors {
		if !authorMatches(trackedAuthor.Name, candidate.Authors) {
			continue
		}
		changed, exists, err := r.authors.ApplyLatestRelease(ctx, trackedAuthor.Name, date, record.Title, book.CleanURL(record.URL))
		if err != nil {
			return err
		}
		if changed {
			trackedAuthors[i].LatestReleaseDate = date
		}
		if exists {
			tracked = append(tracked, trackedAuthor.Name)
		}
	}
	wasNotified, err := r.notified.ApplyRetentionAndExists(ctx, record.ASIN, now)
	if err != nil {
		return err
	}
	if len(tracked) == 0 || wasNotified || !releaseDayJST(date).After(now) {
		return nil
	}
	saved, inserted, err := r.saveCandidate(ctx, record)
	if err != nil {
		return err
	}
	if inserted {
		r.notifyCandidate(ctx, saved.ASIN, fmt.Sprintf("📚 新刊予定があります: %s\n作者: %s\n発売日: %s\nASIN: %s\n%s",
			saved.Title, tracked[0], saved.ReleaseDate.Format(time.DateOnly), saved.ASIN, saved.URL))
	}
	return nil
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
