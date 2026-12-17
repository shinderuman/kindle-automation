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
	if prior, found := r.journal.state.PaperMatches[asin]; found {
		for _, cached := range prior.editions() {
			if slices.ContainsFunc(paper.Editions, func(edition amazon.Edition) bool { return edition.ASIN == cached.KindleASIN }) {
				continue
			}
			if slices.Contains(paper.UnclassifiedEditions, cached.KindleASIN) {
				paper.Editions = append(slices.Clone(paper.Editions), amazon.Edition{ASIN: cached.KindleASIN, Format: "unknown"})
			} else if err := r.forgetPaperEdition(asin, cached.KindleASIN); err != nil {
				return err
			}
		}
	}
	match, verificationErr := r.matchKindleEdition(ctx, paper, sources)
	if match == nil || match.pending {
		return verificationErr
	}
	if match.upcoming {
		pending := r.journal.state.Pending[match.kindle.ASIN]
		return errors.Join(verificationErr, r.completeCandidate(ctx, pending, false, nil))
	}
	if match.saved != nil {
		return verificationErr
	}
	return errors.Join(verificationErr, r.startCandidate(ctx, r.paperCandidate(sources, match), nil, false))
}

func (r *Runner) paperCandidate(sources []storage.BookRecord, match *kindleEditionMatch) candidateWork {
	kindle := match.kindle
	var price book.Price
	if kindle.PriceYen != nil {
		price = book.NewPrice(float64(*kindle.PriceYen))
	}
	product := r.bookRecord(kindle, match.release, price, r.now())
	record := product
	if match.saved != nil {
		record = *match.saved
	}
	return candidateWork{
		Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Paper: &sources[0],
		PaperOtherSources: sources[1:], PaperAlternatives: match.alternatives,
		AuthorRelease: productAuthorRelease(product, kindle.Authors, kindle.PriceYen), UpcomingSaved: match.upcoming, Notify: !match.upcoming,
	}
}

type kindleEditionMatch struct {
	kindle       amazon.Product
	release      time.Time
	saved        *book.KindleBook
	pending      bool
	upcoming     bool
	alternatives []string
}

func (r *Runner) eligibleKindleEdition(ctx context.Context, paperASIN string, kindle amazon.Product, release time.Time) (*kindleEditionMatch, error) {
	_, pending := r.journal.state.Pending[kindle.ASIN]
	match := &kindleEditionMatch{kindle: kindle, release: release, pending: pending}
	known, err := r.known.KnownState(ctx, kindle.ASIN, paperASIN)
	if err != nil {
		return nil, err
	}
	knownEdition := known.Unprocessed != nil || known.NotifiedExists || r.journal.state.Seen[kindle.ASIN]
	if known.Upcoming != nil {
		matchesUpcoming := sameReleaseDay(known.Upcoming.ReleaseDate, release)
		if knownEdition || pending || !matchesUpcoming {
			if err := r.rememberSavedEdition(kindle.ASIN); err != nil {
				return nil, err
			}
		}
		if matchesUpcoming {
			match.saved = known.Upcoming
			match.upcoming = !knownEdition
			return match, nil
		}
	}
	if known.Unprocessed != nil && sameReleaseDay(known.Unprocessed.ReleaseDate, release) {
		match.saved = known.Unprocessed
		return match, nil
	}
	if knownEdition || known.Upcoming != nil || r.journal.state.ObservedUpcoming[kindle.ASIN] || slices.ContainsFunc(r.journal.state.PaperMatches[paperASIN].editions(), func(prior paperMatch) bool {
		return prior.KindleASIN == kindle.ASIN && sameReleaseDay(prior.ReleaseDate, release)
	}) {
		return nil, nil
	}
	return match, nil
}

func (r *Runner) rememberSavedEdition(asin string) error {
	if r.journal.state.Seen[asin] {
		return nil
	}
	return r.journal.update(func(state *candidateState) { state.Seen[asin] = true })
}

func (r *Runner) resumeSavedPaperAlternative(ctx context.Context, pending candidateWork) (bool, error) {
	if pending.Paper == nil || pending.UpcomingSaved || pending.UpcomingRevision != "" || pending.NotificationReady ||
		pending.NotificationStarted || len(pending.PaperAlternatives) == 0 {
		return false, nil
	}
	upcoming, err := r.upcoming.Books(ctx)
	if err != nil {
		return false, err
	}
	saved := make(map[string]book.KindleBook)
	for _, current := range upcoming {
		if current.ASIN != pending.Kindle.Book.ASIN && !slices.Contains(pending.PaperAlternatives, current.ASIN) {
			continue
		}
		if _, exists := saved[current.ASIN]; !exists {
			saved[current.ASIN] = current
			if current.ASIN == pending.Kindle.Book.ASIN {
				if err := r.rememberSavedEdition(current.ASIN); err != nil {
					return false, err
				}
			}
		}
	}
	for _, asin := range pending.PaperAlternatives {
		edition, exists := saved[asin]
		fromUpcoming := exists && sameReleaseDay(edition.ReleaseDate, pending.Kindle.Book.ReleaseDate)
		if !fromUpcoming {
			edition, exists, err = r.tracked.Book(ctx, asin)
			if err != nil {
				return false, err
			}
			if !exists || !sameReleaseDay(edition.ReleaseDate, pending.Kindle.Book.ReleaseDate) {
				continue
			}
		}
		sources, err := r.paper.RecordsForASIN(ctx, pending.Paper.Book.ASIN)
		if err != nil {
			return false, err
		}
		if len(sources) == 0 || !pending.Paper.Matches(sources[0]) ||
			!slices.EqualFunc(pending.PaperOtherSources, sources[1:], storage.BookRecord.Matches) {
			return true, nil
		}
		if _, queued := r.journal.state.Pending[asin]; fromUpcoming && !queued && !r.journal.state.Seen[asin] {
			tracked, err := r.tracked.Exists(ctx, asin)
			if err != nil {
				return false, err
			}
			if !tracked {
				alternative := candidateWork{Kind: PaperToKindle, Kindle: storage.BookRecord{Book: edition}, Paper: &sources[0],
					PaperOtherSources: sources[1:], UpcomingSaved: true}
				return true, r.startCandidate(ctx, alternative, nil, false)
			}
		}
		if fromUpcoming {
			if err := r.rememberSavedEdition(asin); err != nil {
				return false, err
			}
		}
		return true, r.rememberPaperMatch(sources[0], sources[1:], edition)
	}
	return false, nil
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
		if matched && paper.Matches(*pending.Paper) {
			if err := r.rememberPaperMatch(paper, pending.PaperOtherSources, kindle); err != nil {
				return err
			}
		}
	}
	return r.finishCandidate(kindle.ASIN, true)
}

func (r *Runner) rememberPaperMatch(paper storage.BookRecord, otherSources []storage.BookRecord, kindle book.KindleBook) error {
	return r.journal.update(func(state *candidateState) {
		state.recordPaperMatch(paper, otherSources, kindle)
	})
}

func (state *candidateState) recordPaperMatch(paper storage.BookRecord, otherSources []storage.BookRecord, kindle book.KindleBook) {
	asin := paper.Book.ASIN
	matches := state.PaperMatches[asin].editions()
	next := paperMatch{Source: paper, OtherSources: otherSources, KindleASIN: kindle.ASIN, ReleaseDate: kindle.ReleaseDate}
	index := slices.IndexFunc(matches, func(match paperMatch) bool { return match.KindleASIN == kindle.ASIN })
	if index >= 0 {
		matches[index] = next
	} else {
		matches = append(matches, next)
	}
	primary := matches[0]
	primary.Alternatives = matches[1:]
	state.PaperMatches[asin] = primary
}

func (match paperMatch) editions() []paperMatch {
	if match.KindleASIN == "" {
		return nil
	}
	alternatives := match.Alternatives
	match.Alternatives = nil
	return append([]paperMatch{match}, alternatives...)
}

func (r *Runner) savePaperEditions(asin string, matches []paperMatch) error {
	if len(matches) == 0 {
		return r.forgetPaperMatch(asin)
	}
	primary := matches[0]
	primary.Alternatives = matches[1:]
	return r.journal.update(func(state *candidateState) { state.PaperMatches[asin] = primary })
}

func (r *Runner) forgetPaperEdition(paperASIN, editionASIN string) error {
	matches := r.journal.state.PaperMatches[paperASIN].editions()
	matches = slices.DeleteFunc(matches, func(match paperMatch) bool { return match.KindleASIN == editionASIN })
	return r.savePaperEditions(paperASIN, matches)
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
		foundMatch := false
		for _, match := range matches[asin].editions() {
			if !match.Source.Matches(record) ||
				!slices.EqualFunc(match.OtherSources, sources[asin][1:], storage.BookRecord.Matches) {
				continue
			}
			if confirmed == nil {
				confirmed, err = r.savedKindleReleaseDays(ctx)
				if err != nil {
					return nil, err
				}
			}
			if slices.ContainsFunc(confirmed[match.KindleASIN], func(date time.Time) bool {
				return sameReleaseDay(date, match.ReleaseDate)
			}) {
				foundMatch = true
				break
			}
		}
		if !foundMatch {
			queue = append(queue, record.Book)
		}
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

func (r *Runner) matchKindleEdition(ctx context.Context, paper amazon.Product, sources []storage.BookRecord) (*kindleEditionMatch, error) {
	source := sources[0].Book
	asin, paperDate := source.ASIN, source.ReleaseDate
	var failures []error
	var paperDateErr error
	var restriction error
	var selected *kindleEditionMatch
	var sameDayEditions []string
	for _, edition := range paper.Editions {
		cached := r.journal.state.PaperMatches[asin].editions()
		priorIndex := slices.IndexFunc(cached, func(match paperMatch) bool { return match.KindleASIN == edition.ASIN })
		matchedBefore := priorIndex >= 0
		if edition.ASIN == asin || (!matchedBefore && (edition.Format != "kindle" || selected != nil && selected.saved != nil)) {
			continue
		}
		kindle, err := r.catalog.Product(ctx, edition.ASIN)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", edition.ASIN, err))
			if amazon.AccessRestricted(err) {
				restriction = failures[len(failures)-1]
				break
			}
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if kindle.Format != "kindle" {
			if matchedBefore && (kindle.Format == "paper" || kindle.Format == "other") {
				if err := r.forgetPaperEdition(asin, edition.ASIN); err != nil {
					return nil, err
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
		if matchedBefore && (!sameReleaseDay(cached[priorIndex].ReleaseDate, release) || (paperDateErr == nil && !matchesPaper)) {
			if err := r.forgetPaperEdition(asin, edition.ASIN); err != nil {
				return nil, err
			}
		}
		if paperDateErr != nil {
			continue
		}
		if !matchesPaper {
			r.logger.Info("edition_mismatch", "asin", asin, "kindle_asin", edition.ASIN)
			continue
		}
		if !slices.Contains(sameDayEditions, kindle.ASIN) {
			sameDayEditions = append(sameDayEditions, kindle.ASIN)
		}
		match, err := r.eligibleKindleEdition(ctx, asin, kindle, release)
		if err != nil {
			return nil, err
		}
		if match == nil {
			continue
		}
		if selected != nil && selected.saved != nil {
			if matchedBefore && match.saved != nil && selected.kindle.ASIN != kindle.ASIN {
				if err := r.journal.update(func(state *candidateState) {
					state.recordPaperMatch(sources[0], sources[1:], *match.saved)
				}); err != nil {
					return nil, err
				}
			}
			continue
		}
		if match.saved == nil && (kindle.PriceYen == nil || *kindle.PriceYen <= 0) {
			failures = append(failures, fmt.Errorf("%s: Kindle purchase price unavailable", edition.ASIN))
			continue
		}
		if match.saved != nil {
			err = r.journal.update(func(state *candidateState) {
				if match.upcoming && !match.pending {
					r.paperCandidate(sources, match).save(state)
				} else {
					state.recordPaperMatch(sources[0], sources[1:], *match.saved)
				}

			})
			if err != nil {
				return nil, err
			}
		}
		if selected == nil || match.saved != nil || selected.pending && !match.pending {
			selected = match
		}
	}
	if selected != nil && ctx.Err() == nil {
		selected.alternatives = slices.DeleteFunc(sameDayEditions, func(asin string) bool { return asin == selected.kindle.ASIN })
		return selected, restriction
	}
	return nil, errors.Join(failures...)
}
