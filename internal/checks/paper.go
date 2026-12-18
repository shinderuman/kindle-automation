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
	paperDate := source.Book.ReleaseDate
	var failures []error
	var selected book.KindleBook
	for _, edition := range paper.Editions {
		if edition.ASIN == asin || edition.Format != "kindle" {
			continue
		}
		if paperDate.IsZero() {
			paperDate, err = time.Parse(time.DateOnly, paper.ReleaseDate)
			if err != nil {
				return fmt.Errorf("paper release date unavailable")
			}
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
		if !sameReleaseDay(paperDate, release) {
			continue
		}
		known, err := r.known.KnownState(ctx, kindle.ASIN, asin)
		if err != nil || !known.PaperBookExists {
			return err
		}
		if _, pending := r.journal.state.Pending[kindle.ASIN]; pending {
			return errors.Join(failures...)
		}
		if known.Unprocessed != nil && sameReleaseDay(known.Unprocessed.ReleaseDate, release) {
			return r.finishCandidate(kindle.ASIN, &source, *known.Unprocessed)
		}
		seen := known.NotifiedExists || r.journal.state.Seen[kindle.ASIN]
		if known.Upcoming != nil && sameReleaseDay(known.Upcoming.ReleaseDate, release) {
			if seen {
				return r.finishCandidate(kindle.ASIN, &source, *known.Upcoming)
			}
			return r.startCandidate(ctx, kindle.ASIN, candidateWork{Kind: PaperToKindle, Paper: &source})
		}
		if known.Upcoming != nil && !seen {
			if err := r.finishCandidate(kindle.ASIN, nil, *known.Upcoming); err != nil {
				return err
			}
		}
		if known.Unprocessed != nil || known.Upcoming != nil || seen {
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
	current, exists, err := r.paper.Record(ctx, asin)
	if err != nil || !exists {
		return err
	}
	if !current.Matches(source) {
		return storage.ErrTargetChanged
	}
	return r.saveCandidate(ctx, selected, candidateWork{Kind: PaperToKindle, Paper: &source})
}

func (r *Runner) paperQueue(ctx context.Context) ([]book.KindleBook, error) {
	records, err := r.paper.Records(ctx)
	if err != nil {
		return nil, err
	}
	var confirmed map[string][]time.Time
	var queue []book.KindleBook
	for _, record := range records {
		match, exists := r.journal.state.PaperMatches[record.Book.ASIN]
		if exists && match.Source.Matches(record) {
			if confirmed == nil {
				confirmed, err = r.savedKindleReleaseDays(ctx)
				if err != nil {
					return nil, err
				}
			}
			if slices.ContainsFunc(confirmed[match.KindleASIN], func(day time.Time) bool {
				return sameReleaseDay(day, match.ReleaseDate)
			}) {
				continue
			}
		}
		queue = append(queue, record.Book)
	}
	return book.DedupBooks(queue), nil
}

func (r *Runner) savedKindleReleaseDays(ctx context.Context) (map[string][]time.Time, error) {
	dates := make(map[string][]time.Time)
	for _, list := range []*storage.BookFileStore{r.upcoming, r.tracked} {
		books, err := list.Books(ctx)
		if err != nil {
			return nil, err
		}
		for _, kindle := range book.DedupBooks(books) {
			dates[kindle.ASIN] = append(dates[kindle.ASIN], kindle.ReleaseDate)
		}
	}
	return dates, nil
}
