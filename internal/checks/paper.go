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
	if r.journal.state.RetainedPaper[asin] {
		return nil
	}
	source, exists, err := r.paper.Record(ctx, asin)
	if err != nil || !exists {
		return err
	}
	previous, deletePending := r.journal.state.PaperChecks[asin]
	if deletePending && !source.Matches(previous) {
		return errors.Join(storage.ErrTargetChanged, r.retainPaper(asin))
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
	if !deletePending && paper.PriceYen != nil && *paper.PriceYen > 0 && !source.Book.CurrentPrice.Valid() {
		price := book.NewPrice(float64(*paper.PriceYen))
		applied, err := r.paper.UpdateOneBook(ctx, asin, func(old book.KindleBook) book.KindleBook {
			if !old.CurrentPrice.Valid() {
				old.CurrentPrice = price
				old.MaxPrice = price
			}
			return old
		})
		if err != nil || !applied {
			return err
		}
	}
	checked, paperExists, err := r.paper.Record(ctx, asin)
	if err != nil || !paperExists {
		return err
	}
	kindle, release, err := r.matchKindleEdition(ctx, asin, paper, checked.Book.ReleaseDate)
	if err != nil || kindle.ASIN == "" {
		return err
	}
	known, err := r.known.KnownState(ctx, kindle.ASIN, asin)
	if err != nil {
		return err
	}
	if !known.PaperBookExists {
		return nil
	}
	if _, pending := r.journal.state.Pending[kindle.ASIN]; pending {
		return nil
	}
	if known.UnprocessedExists || known.NotifiedExists || r.journal.state.Seen[kindle.ASIN] {
		matching, err := r.hasMatchingSavedKindle(ctx, kindle.ASIN, release)
		if err != nil {
			return err
		}
		if !matching {
			r.logger.Info("matching_saved_kindle_missing", "asin", kindle.ASIN, "paper_asin", asin)
			return nil
		}
		return r.deletePaper(ctx, checked, kindle.ASIN, release)
	}
	record := r.bookRecord(kindle, release, book.NewPrice(float64(*kindle.PriceYen)), r.now())
	return r.startCandidate(ctx, candidateWork{Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Paper: &checked, UpcomingSaved: known.UpcomingExists, Notify: !known.UpcomingExists})
}

func (r *Runner) hasMatchingSavedKindle(ctx context.Context, asin string, release time.Time) (bool, error) {
	for _, list := range []*storage.BookFileStore{r.upcoming, r.tracked} {
		candidate, exists, err := list.Book(ctx, asin)
		if err != nil {
			return false, err
		}
		if exists && sameReleaseDay(candidate.ReleaseDate, release) {
			return true, nil
		}
	}
	return false, nil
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
