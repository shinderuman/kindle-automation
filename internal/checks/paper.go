package checks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

func (r *Runner) checkPaperBook(ctx context.Context, asin string) error {
	sources, err := r.paper.RecordsForASIN(ctx, asin)
	if err != nil || len(sources) == 0 {
		return err
	}
	paper, err := r.catalog.Product(ctx, asin)
	if err != nil {
		return err
	}
	switch paper.Format {
	case "kindle", "other":
		r.logger.Info("not_paper_book", "asin", asin, "format", paper.Format)
		return nil
	case "paper":
	default:
		return fmt.Errorf("paper book format unavailable for %s", asin)
	}
	if paper.PriceYen != nil && *paper.PriceYen > 0 && !sources[0].Book.CurrentPrice.Valid() {
		price := book.NewPrice(float64(*paper.PriceYen))
		sources, err = r.paper.FillMissingPrice(ctx, sources, price)
		if errors.Is(err, storage.ErrTargetRemoved) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	source := sources[0]
	var failures []error
	var selected book.KindleBook
	for _, edition := range paper.Editions {
		if edition.ASIN == asin || edition.Format != "kindle" {
			continue
		}
		if source.Book.ReleaseDate.IsZero() {
			return fmt.Errorf("paper release date unavailable for %s", asin)
		}
		kindle, err := r.catalog.Product(ctx, edition.ASIN)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", edition.ASIN, err))
			if ctx.Err() != nil || amazon.AccessRestricted(err) {
				return errors.Join(failures...)
			}
			continue
		}
		release, err := time.Parse(time.DateOnly, kindle.ReleaseDate)
		if kindle.Format != "kindle" || err != nil {
			failures = append(failures, fmt.Errorf("%s: Kindle edition or release date unavailable", edition.ASIN))
			continue
		}
		if !sameReleaseDay(source.Book.ReleaseDate, release) {
			continue
		}
		known, err := r.known.KnownState(ctx, kindle.ASIN, asin)
		if err != nil || !known.PaperBookExists {
			return err
		}
		if known.Unprocessed != nil && sameReleaseDay(known.Unprocessed.ReleaseDate, release) {
			return r.paper.DeleteChecked(ctx, sources)
		}
		if known.NotifiedExists {
			return r.paper.DeleteChecked(ctx, sources)
		}
		if known.Upcoming != nil {
			if sameReleaseDay(known.Upcoming.ReleaseDate, release) {
				selected = *known.Upcoming
				break
			}
			continue
		}
		if known.Unprocessed != nil {
			continue
		}
		if kindle.PriceYen == nil || *kindle.PriceYen <= 0 {
			failures = append(failures, fmt.Errorf("%s: Kindle purchase price unavailable", edition.ASIN))
			continue
		}
		if selected.ASIN == "" {
			selected = r.bookRecord(kindle, release, book.NewPrice(float64(*kindle.PriceYen)), r.now())
		}
	}
	if selected.ASIN == "" {
		return errors.Join(failures...)
	}
	current, err := r.paper.RecordsForASIN(ctx, asin)
	if err != nil || len(current) == 0 {
		return err
	}
	if !slices.EqualFunc(current, sources, storage.BookRecord.Matches) {
		return storage.ErrTargetChanged
	}
	saved, inserted, err := r.saveCandidate(ctx, selected)
	if err != nil {
		return err
	}
	if inserted {
		paperLine := "📕 紙書籍(価格取得不可): " + source.Book.URL
		if source.Book.CurrentPrice.Valid() {
			paperLine = fmt.Sprintf("📕 紙書籍(%.0f円): %s", source.Book.CurrentPrice.Yen(), source.Book.URL)
		}
		r.notifyCandidate(ctx, saved.ASIN, fmt.Sprintf("📚 新刊予定があります: %s\n%s\n📱 電子書籍(%.0f円): %s",
			saved.Title, paperLine, saved.CurrentPrice.Yen(), saved.URL))
	}
	return r.paper.DeleteChecked(ctx, sources)
}
