package checks

import (
	"bytes"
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
		return r.forgetPaperMatch(asin)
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
	source, otherSources := sources[0], sources[1:]
	if prior, found := r.journal.state.PaperMatches[asin]; found && !slices.ContainsFunc(paper.Editions, func(edition amazon.Edition) bool {
		return edition.ASIN == prior.KindleASIN
	}) {
		if slices.Contains(paper.UnclassifiedEditions, prior.KindleASIN) {
			paper.Editions = append([]amazon.Edition{{ASIN: prior.KindleASIN, Format: "unknown"}}, paper.Editions...)
		} else if err := r.forgetPaperMatch(asin); err != nil {
			return err
		}
	}
	kindle, release, err := r.matchKindleEdition(ctx, asin, paper, source.Book.ReleaseDate)
	if err != nil {
		return err
	}
	if prior, found := r.journal.state.PaperMatches[asin]; found &&
		(prior.KindleASIN != kindle.ASIN || !sameReleaseDay(prior.ReleaseDate, release)) {
		if err := r.forgetPaperMatch(asin); err != nil {
			return err
		}
	}
	if kindle.ASIN == "" {
		return nil
	}
	known, err := r.known.KnownState(ctx, kindle.ASIN, asin)
	if err != nil {
		return err
	}
	if _, pending := r.journal.state.Pending[kindle.ASIN]; pending {
		return nil
	}
	if known.UnprocessedExists || known.NotifiedExists || r.journal.state.Seen[kindle.ASIN] {
		for _, list := range []*storage.BookFileStore{r.upcoming, r.tracked} {
			current, exists, err := list.Book(ctx, kindle.ASIN)
			if err != nil {
				return err
			}
			if exists && sameReleaseDay(current.ReleaseDate, release) {
				return r.rememberPaperMatch(source, otherSources, current)
			}
		}
		return nil
	}
	record := r.bookRecord(kindle, release, book.NewPrice(float64(*kindle.PriceYen)), r.now())
	return r.startCandidate(ctx, candidateWork{
		Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Paper: &source,
		PaperOtherSources: otherSources,
		AuthorRelease:     productAuthorRelease(record, kindle.Authors, kindle.PriceYen), UpcomingSaved: known.UpcomingExists, Notify: !known.UpcomingExists,
	}, nil, false)
}

func (pending candidateWork) matchesPaperDate(source storage.BookRecord) bool {
	date := source.Book.ReleaseDate
	if date.IsZero() && pending.Paper.Book.ReleaseDate.IsZero() &&
		bytes.Equal(source.Extra["ReleaseDate"], pending.Paper.Extra["ReleaseDate"]) {
		date = pending.Kindle.Book.ReleaseDate
	}
	return sameReleaseDay(date, pending.Kindle.Book.ReleaseDate)
}

func (r *Runner) currentMatchedPaper(ctx context.Context, pending candidateWork) (storage.BookRecord, bool, error) {
	latest, exists, err := r.paper.Record(ctx, pending.Paper.Book.ASIN)
	if err == nil && !exists && pending.PaperDeleteStarted {
		return *pending.Paper, true, nil
	}
	return latest, exists && pending.matchesPaperDate(latest), err
}

func (r *Runner) finishPaperCandidate(ctx context.Context, pending candidateWork, kindle book.KindleBook) error {
	if pending.Paper != nil {
		paper, matched, err := r.currentMatchedPaper(ctx, pending)
		if err != nil {
			return err
		}
		if matched {
			if err := r.rememberPaperMatch(paper, pending.PaperOtherSources, kindle); err != nil {
				return err
			}
		}
	}
	return r.finishCandidate(kindle.ASIN, true)
}

func (r *Runner) rememberPaperMatch(paper storage.BookRecord, otherSources []storage.BookRecord, kindle book.KindleBook) error {
	asin := paper.Book.ASIN
	previous := r.journal.state.PaperMatches[asin]
	if previous.KindleASIN == kindle.ASIN && sameReleaseDay(previous.ReleaseDate, kindle.ReleaseDate) &&
		previous.Source.Matches(paper) && slices.EqualFunc(previous.OtherSources, otherSources, storage.BookRecord.Matches) {
		return nil
	}
	return r.journal.update(func(state *candidateState) {
		state.PaperMatches[asin] = paperMatch{
			Source: paper, OtherSources: otherSources, KindleASIN: kindle.ASIN, ReleaseDate: kindle.ReleaseDate,
		}
	})
}

func (r *Runner) forgetPaperMatch(asin string) error {
	if _, exists := r.journal.state.PaperMatches[asin]; !exists {
		return nil
	}
	return r.journal.update(func(state *candidateState) { delete(state.PaperMatches, asin) })
}

func (r *Runner) paperQueue(ctx context.Context) ([]book.KindleBook, error) {
	records, err := r.paper.Records(ctx)
	if err != nil {
		return nil, err
	}
	var matches map[string]paperMatch
	if r.journal != nil {
		matches = r.journal.state.PaperMatches
	}
	sources := make(map[string][]storage.BookRecord, len(matches))
	for _, record := range records {
		if _, tracked := matches[record.Book.ASIN]; tracked {
			sources[record.Book.ASIN] = append(sources[record.Book.ASIN], record)
		}
	}
	var confirmed map[string][]time.Time
	seen := make(map[string]bool, len(records))
	queue := make([]book.KindleBook, 0, len(records))
	for _, record := range records {
		asin := record.Book.ASIN
		if asin != "" && seen[asin] {
			continue
		}
		seen[asin] = true
		if match, found := matches[asin]; found && match.Source.Matches(record) &&
			slices.EqualFunc(match.OtherSources, sources[asin][1:], storage.BookRecord.Matches) {
			if confirmed == nil {
				confirmed, err = r.savedKindleReleaseDays(ctx)
				if err != nil {
					return nil, err
				}
			}
			if slices.ContainsFunc(confirmed[match.KindleASIN], func(date time.Time) bool {
				return sameReleaseDay(date, match.ReleaseDate)
			}) {
				continue
			}
		}
		queue = append(queue, record.Book)
	}
	return queue, nil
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

func (r *Runner) matchKindleEdition(ctx context.Context, asin string, paper amazon.Product, paperDate time.Time) (amazon.Product, time.Time, error) {
	var failures []error
	var paperDateErr error
	for _, edition := range paper.Editions {
		prior, matchedBefore := r.journal.state.PaperMatches[asin]
		matchedBefore = matchedBefore && prior.KindleASIN == edition.ASIN
		if edition.ASIN == asin || (edition.Format != "kindle" && !matchedBefore) {
			continue
		}
		kindle, err := r.catalog.Product(ctx, edition.ASIN)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", edition.ASIN, err))
			if ctx.Err() != nil || amazon.AccessRestricted(err) {
				break
			}
			continue
		}
		if kindle.Format != "kindle" {
			if matchedBefore && (kindle.Format == "paper" || kindle.Format == "other") {
				if err := r.forgetPaperMatch(asin); err != nil {
					return amazon.Product{}, time.Time{}, err
				}
			}
			failures = append(failures, fmt.Errorf("%s: Kindle edition unavailable", edition.ASIN))
			continue
		}
		release, err := time.Parse(time.DateOnly, kindle.ReleaseDate)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: Kindle release date unavailable", edition.ASIN))
			continue
		}
		if paperDate.IsZero() && paperDateErr == nil {
			paperDate, paperDateErr = time.Parse(time.DateOnly, paper.ReleaseDate)
			if paperDateErr != nil {
				failures = append(failures, fmt.Errorf("paper release date unavailable"))
			}
		}
		matchesPaper := paperDateErr == nil && sameReleaseDay(paperDate, release)
		if matchedBefore && (!sameReleaseDay(prior.ReleaseDate, release) || (paperDateErr == nil && !matchesPaper)) {
			if err := r.forgetPaperMatch(asin); err != nil {
				return amazon.Product{}, time.Time{}, err
			}
		}
		if paperDateErr != nil {
			continue
		}
		if !matchesPaper {
			r.logger.Info("edition_mismatch", "asin", asin, "kindle_asin", edition.ASIN)
			continue
		}
		if kindle.PriceYen == nil || *kindle.PriceYen <= 0 {
			failures = append(failures, fmt.Errorf("%s: Kindle purchase price unavailable", edition.ASIN))
			continue
		}
		return kindle, release, nil
	}
	return amazon.Product{}, time.Time{}, errors.Join(failures...)
}
