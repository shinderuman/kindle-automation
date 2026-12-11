package checks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

func (r *Runner) checkPaperBook(ctx context.Context, asin string) error {
	source, exists, err := r.paper.Record(ctx, asin)
	if err != nil || !exists {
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
	if paper.PriceYen != nil && *paper.PriceYen > 0 && !source.Book.CurrentPrice.Valid() {
		price := book.NewPrice(float64(*paper.PriceYen))
		source, err = r.paper.FillMissingPrice(ctx, source, price)
		if errors.Is(err, storage.ErrTargetRemoved) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	kindle, release, err := r.matchKindleEdition(ctx, asin, paper, source.Book.ReleaseDate)
	if err != nil || kindle.ASIN == "" {
		return err
	}
	known, err := r.known.KnownState(ctx, kindle.ASIN, asin)
	if err != nil {
		return err
	}
	if _, pending := r.journal.state.Pending[kindle.ASIN]; pending {
		return nil
	}
	if known.UnprocessedExists || known.NotifiedExists || r.journal.state.Seen[kindle.ASIN] {
		return nil
	}
	record := r.bookRecord(kindle, release, book.NewPrice(float64(*kindle.PriceYen)), r.now())
	return r.startCandidate(ctx, candidateWork{Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Paper: &source, UpcomingSaved: known.UpcomingExists, Notify: !known.UpcomingExists})
}

func (r *Runner) matchKindleEdition(ctx context.Context, asin string, paper amazon.Product, paperDate time.Time) (amazon.Product, time.Time, error) {
	var failures []error
	for _, edition := range paper.Editions {
		if edition.ASIN == asin || edition.Format != "kindle" {
			continue
		}
		if paperDate.IsZero() {
			var err error
			paperDate, err = time.Parse(time.DateOnly, paper.ReleaseDate)
			if err != nil {
				return amazon.Product{}, time.Time{}, fmt.Errorf("paper release date unavailable")
			}
		}
		kindle, err := r.catalog.Product(ctx, edition.ASIN)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", edition.ASIN, err))
			if ctx.Err() != nil || amazon.AccessRestricted(err) {
				break
			}
			continue
		}
		if kindle.Format != "kindle" || kindle.PriceYen == nil || *kindle.PriceYen <= 0 {
			failures = append(failures, fmt.Errorf("%s: Kindle edition or purchase price unavailable", edition.ASIN))
			continue
		}
		release, err := time.Parse(time.DateOnly, kindle.ReleaseDate)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: Kindle release date unavailable", edition.ASIN))
			continue
		}
		if sameReleaseDay(paperDate, release) {
			return kindle, release, nil
		}
		r.logger.Info("edition_mismatch", "asin", asin, "kindle_asin", edition.ASIN)
	}
	return amazon.Product{}, time.Time{}, errors.Join(failures...)
}
