package checks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

func (r *Runner) rememberNotified(ctx context.Context) error {
	records, err := r.notified.Books(ctx)
	if err != nil {
		return err
	}
	var newASINs []string
	for _, record := range records {
		if _, pending := r.journal.state.Pending[record.ASIN]; record.ASIN != "" && !pending && !r.journal.state.Seen[record.ASIN] {
			newASINs = append(newASINs, record.ASIN)
		}
	}
	if len(newASINs) == 0 {
		return nil
	}
	return r.journal.update(func(state *candidateState) {
		for _, asin := range newASINs {
			state.Seen[asin] = true
		}
	})
}

func (r *Runner) resumeCandidates(ctx context.Context, kind Kind, run *newReleaseRun) (map[string]bool, []error) {
	resumedPaper := make(map[string]bool)
	var failures []error
	if kind == NewRelease {
		for _, asin := range slices.Sorted(maps.Keys(r.journal.state.AuthorUpdates)) {
			if ctx.Err() != nil {
				return resumedPaper, failures
			}
			if pending, exists := r.journal.state.Pending[asin]; exists && pending.Kind == PaperToKindle && len(pending.authors()) > 0 {
				continue
			}
			if err := r.updatePaperAuthors(ctx, r.journal.state.AuthorUpdates[asin], true); err != nil {
				failures = append(failures, fmt.Errorf("resume author update %s: %w", asin, err))
				if amazon.AccessRestricted(err) {
					return resumedPaper, failures
				}
			}
		}
	}
	for _, asin := range slices.Sorted(maps.Keys(r.journal.state.Pending)) {
		if ctx.Err() != nil {
			break
		}
		pending := r.journal.state.Pending[asin]
		if pending.Kind == kind {
			if pending.Paper != nil {
				resumedPaper[pending.Paper.Book.ASIN] = true
			}
			if err := r.completeCandidate(ctx, pending, true, run); err != nil {
				failures = append(failures, fmt.Errorf("resume %s: %w", asin, err))
				if amazon.AccessRestricted(err) {
					break
				}
			}
		} else if kind == NewRelease && pending.Kind == PaperToKindle && !pending.AuthorsApplied && len(pending.authors()) > 0 {
			if err := r.updatePaperAuthors(ctx, pending, false); err != nil {
				failures = append(failures, fmt.Errorf("resume author update %s: %w", asin, err))
				if amazon.AccessRestricted(err) {
					break
				}
			}
		}
	}
	return resumedPaper, failures
}

func (r *Runner) startCandidate(ctx context.Context, pending candidateWork, run *newReleaseRun, fetchedProduct bool) error {
	asin := pending.Kindle.Book.ASIN
	if current, exists := r.journal.state.Pending[asin]; exists {
		if pending.Author == "" {
			return nil
		}
		release := pending.authorRelease()
		previous := current.authorRelease()
		if previous.FromProduct && !release.FromProduct {
			release = previous
		}
		previousAuthors := current.authors()
		var authors []string
		for _, author := range slices.Concat(previousAuthors, pending.authors()) {
			if !slices.Contains(authors, author) && (!release.FromProduct || authorMatches(author, release.Contributors)) {
				authors = append(authors, author)
			}
		}
		refreshed := current.refreshUpcoming(release)
		if !slices.Equal(authors, previousAuthors) || !release.matches(previous) || refreshed {
			current.setAuthors(authors)
			current.AuthorRelease = &release
			current.AuthorsApplied = false
			if err := r.savePending(current); err != nil {
				return err
			}
		}
		if current.Kind == PaperToKindle && !current.AuthorsApplied && len(current.authors()) > 0 {
			return r.updatePaperAuthors(ctx, current, false)
		}
		if fetchedProduct && current.canRefreshUpcoming() && release.PurchasePriceYen != nil && !r.belowNewReleaseMinimum(release) {
			return r.completeCandidate(ctx, current, false, run)
		}
		return nil
	}
	if err := r.savePending(pending); err != nil {
		return err
	}
	return r.completeCandidate(ctx, pending, false, run)
}

func (r *Runner) savePending(pending candidateWork) error {
	return r.journal.update(pending.save)
}

func (pending candidateWork) save(state *candidateState) {
	state.Pending[pending.Kindle.Book.ASIN] = pending
}

func (r *Runner) completeCandidate(ctx context.Context, pending candidateWork, resume bool, run *newReleaseRun) error {
	asin := pending.Kindle.Book.ASIN
	if pending.NotificationStarted {
		if pending.Kind == NewRelease {
			run.protectCandidateAuthors(pending)
		}
		r.logger.WarnContext(ctx, "candidate_notification_outcome_unknown", "asin", asin)
		return r.finishCandidate(asin, true)
	}
	var trackedAuthor bool
	if pending.Kind == NewRelease {
		previous := pending.AuthorRelease
		if err := r.verifyCandidateRelease(ctx, &pending, resume); err != nil {
			return err
		}
		release := pending.authorRelease()
		if previous != pending.AuthorRelease && release.FromProduct && len(release.Contributors) > 0 {
			run.contributors[asin] = release.Contributors
		}
		if pending.canRefreshUpcoming() && release.FromProduct {
			if err := r.reconcileCandidateAuthors(ctx, asin, "", pending, release.Contributors); err != nil {
				return err
			}
			if r.excludesTitle(release.Title) {
				run.excluded[asin] = true
				return r.finishStaleCandidate(ctx, pending)
			}
			if !releaseDayJST(release.Date).After(r.now()) {
				run.excluded[asin] = true
			} else if previous != pending.AuthorRelease && release.PurchasePriceYen == nil {
				return fmt.Errorf("purchase price unavailable for Kindle edition %s", asin)
			}
			if resume {
				if err := r.addConfirmedAuthors(ctx, &pending, release.Contributors); err != nil {
					return err
				}
			}
			refreshed := pending.refreshUpcoming(release)
			if previous != pending.AuthorRelease || refreshed {
				if err := r.savePending(pending); err != nil {
					return err
				}
			}
			if r.belowNewReleaseMinimum(release) {
				if run.excluded[asin] {
					return r.finishStaleCandidate(ctx, pending)
				}
				return nil
			}
		}
		var err error
		trackedAuthor, err = r.applyCandidateAuthors(ctx, &pending, run)
		if err != nil {
			return err
		}
		run.protectCandidateAuthors(pending)
	}
	bookRecord := pending.Kindle.Book
	checked := pending.Paper
	if checked != nil {
		latest, exists, err := r.paper.Record(ctx, checked.Book.ASIN)
		if err != nil {
			return err
		}
		switch {
		case !exists && pending.PaperDeleteStarted:
		case !exists:
			r.logger.InfoContext(ctx, "candidate_paper_changed", "asin", asin, "paper_asin", checked.Book.ASIN)
			return r.finishStaleCandidate(ctx, pending)
		case !latest.Matches(*checked):
			if !resume {
				return errors.Join(storage.ErrTargetChanged, r.finishStaleCandidate(ctx, pending))
			}
			if !pending.UpcomingSaved || !pending.matchesPaperDate(latest) {
				return r.finishStaleCandidate(ctx, pending)
			}
			pending.Paper = &latest
			if err := r.savePending(pending); err != nil {
				return err
			}
		}
	}
	if pending.Kind == NewRelease && (!trackedAuthor ||
		(!pending.NotificationReady && !releaseDayJST(bookRecord.ReleaseDate).After(r.now()))) {
		return r.finishStaleCandidate(ctx, pending)
	}
	if pending.NotificationReady {
		return r.sendCandidate(ctx, pending)
	}
	if err := r.saveUpcoming(ctx, &pending); err != nil {
		return err
	}
	upcoming, exists, err := r.upcoming.Record(ctx, asin)
	if err != nil {
		return err
	}
	if !pending.UpcomingSaved || !exists {
		return r.finishCandidate(asin, true)
	}
	if pending.Paper != nil && !sameReleaseDay(upcoming.Book.ReleaseDate, pending.Kindle.Book.ReleaseDate) {
		return r.finishCandidate(asin, true)
	}
	if _, err := r.notified.InsertIfMissing(ctx, bookRecord); err != nil {
		return err
	}
	if !pending.Notify {
		return r.finishPaperCandidate(ctx, pending, upcoming.Book)
	}
	pending.NotificationReady = true
	if err := r.savePending(pending); err != nil {
		return err
	}
	return r.sendCandidate(ctx, pending)
}

func (pending candidateWork) authors() []string {
	if pending.Author == "" {
		return pending.Coauthors
	}
	return append([]string{pending.Author}, pending.Coauthors...)
}

func (pending *candidateWork) setAuthors(authors []string) {
	pending.Author, pending.Coauthors = "", nil
	if len(authors) > 0 {
		pending.Author, pending.Coauthors = authors[0], authors[1:]
	}
}

func (r *Runner) addConfirmedAuthors(ctx context.Context, pending *candidateWork, contributors []string) error {
	tracked, err := r.authors.Authors(ctx)
	if err != nil {
		return err
	}
	authors := slices.DeleteFunc(slices.Clone(pending.authors()), func(author string) bool {
		return !authorMatches(author, contributors)
	})
	for _, author := range tracked {
		if authorMatches(author.Name, contributors) && !slices.Contains(authors, author.Name) {
			authors = append(authors, author.Name)
		}
	}
	pending.setAuthors(authors)
	return nil
}

func (r *Runner) reconcileCandidateAuthors(ctx context.Context, asin, queryAuthor string, pending candidateWork, contributors []string) error {
	if len(contributors) == 0 {
		return nil
	}
	previous := r.journal.state.RejectedContributors[asin]
	rejected := make(map[string][]storage.AuthorReleaseWrite, len(previous))
	for author, history := range previous {
		if !authorMatches(author, contributors) {
			rejected[author] = history
		}
	}
	if queryAuthor != "" && !authorMatches(queryAuthor, contributors) {
		if _, recorded := rejected[queryAuthor]; !recorded {
			rejected[queryAuthor] = nil
		}
	}
	if pending.canRefreshUpcoming() {
		for _, author := range pending.authors() {
			if _, recorded := rejected[author]; !recorded && !authorMatches(author, contributors) {
				rejected[author] = nil
			}
		}
		for author, history := range pending.AuthorReleaseWrites {
			if !authorMatches(author, contributors) {
				rejected[author] = history
			}
		}
	}
	if !maps.EqualFunc(previous, rejected, func(first, second []storage.AuthorReleaseWrite) bool {
		return slices.EqualFunc(first, second, sameAuthorWrite)
	}) {
		if err := r.journal.update(func(state *candidateState) {
			if len(rejected) == 0 {
				delete(state.RejectedContributors, asin)
			} else {
				state.RejectedContributors[asin] = rejected
			}
		}); err != nil {
			return err
		}
	}
	if pending.canRefreshUpcoming() {
		for _, author := range slices.Sorted(maps.Keys(pending.AuthorReleaseWrites)) {
			if authorMatches(author, contributors) {
				continue
			}
			var history []storage.AuthorReleaseWrite
			for _, key := range slices.Sorted(maps.Keys(r.journal.state.RejectedContributors)) {
				history = append(history, r.journal.state.RejectedContributors[key][author]...)
			}
			if err := r.authors.RestoreLatestRelease(ctx, author, history); err != nil {
				return err
			}
		}
	}
	return nil
}

func sameAuthorWrite(first, second storage.AuthorReleaseWrite) bool {
	return first.Equal(second)
}

func (pending candidateWork) authorRelease() candidateAuthorRelease {
	if pending.AuthorRelease != nil {
		return *pending.AuthorRelease
	}
	b := pending.Kindle.Book
	return candidateAuthorRelease{Date: b.ReleaseDate, Title: b.Title, URL: book.CleanURL(b.URL)}
}

func productAuthorRelease(record book.KindleBook, contributors []string, purchasePrice *int) *candidateAuthorRelease {
	return &candidateAuthorRelease{
		Date: record.ReleaseDate, Title: record.Title, URL: book.CleanURL(record.URL),
		FromProduct: true, Contributors: slices.Clone(contributors), PurchasePriceYen: purchasePrice,
	}
}

func (release candidateAuthorRelease) matches(other candidateAuthorRelease) bool {
	samePrice := release.PurchasePriceYen == nil && other.PurchasePriceYen == nil ||
		release.PurchasePriceYen != nil && other.PurchasePriceYen != nil && *release.PurchasePriceYen == *other.PurchasePriceYen
	return release.Date.Equal(other.Date) && release.Title == other.Title && release.URL == other.URL &&
		release.FromProduct == other.FromProduct && slices.Equal(release.Contributors, other.Contributors) && samePrice
}

func (pending candidateWork) needsAuthorProduct() bool {
	release := pending.authorRelease()
	return pending.Kind == PaperToKindle && !release.FromProduct || release.FromProduct && len(release.Contributors) == 0
}

func (pending candidateWork) canRefreshUpcoming() bool {
	return pending.Kind == NewRelease && !pending.UpcomingSaved && pending.UpcomingRevision == "" &&
		!pending.NotificationReady && !pending.NotificationStarted
}

func (pending *candidateWork) refreshUpcoming(release candidateAuthorRelease) bool {
	if !pending.canRefreshUpcoming() || !release.FromProduct {
		return false
	}
	record := &pending.Kindle.Book
	changed := record.Title != release.Title || !record.ReleaseDate.Equal(release.Date)
	record.Title, record.ReleaseDate = release.Title, release.Date
	if release.PurchasePriceYen != nil {
		price := book.NewPrice(float64(*release.PurchasePriceYen))
		changed = changed || record.CurrentPrice != price || record.MaxPrice != price
		record.CurrentPrice, record.MaxPrice = price, price
	}
	return changed
}

func (r *Runner) belowNewReleaseMinimum(release candidateAuthorRelease) bool {
	return release.PurchasePriceYen != nil && *release.PurchasePriceYen <= r.config.NewReleaseChecker.MinPrice
}

func (r *Runner) verifyCandidateRelease(ctx context.Context, pending *candidateWork, resume bool) error {
	refresh := resume && pending.canRefreshUpcoming()
	if (!pending.needsAuthorProduct() && !refresh) || (len(pending.authors()) == 0 && len(pending.AuthorReleaseWrites) == 0) {
		return nil
	}
	asin := pending.Kindle.Book.ASIN
	product, err := r.catalog.Product(ctx, asin)
	if err != nil {
		return err
	}
	date, err := time.Parse(time.DateOnly, product.ReleaseDate)
	if err != nil || product.Format != "kindle" || product.Title == "" || len(product.Authors) == 0 {
		return fmt.Errorf("cannot verify Kindle authors and release for %s", asin)
	}
	record := pending.Kindle.Book
	record.Title, record.ReleaseDate = product.Title, date
	pending.AuthorRelease = productAuthorRelease(record, product.Authors, product.PriceYen)
	return nil
}

func (r *Runner) applyCandidateAuthors(ctx context.Context, pending *candidateWork, run *newReleaseRun) (bool, error) {
	authors := pending.authors()
	if len(authors) == 0 {
		return false, nil
	}
	if err := r.verifyCandidateRelease(ctx, pending, false); err != nil {
		return false, err
	}
	release := pending.authorRelease()
	if release.FromProduct {
		authors = slices.DeleteFunc(slices.Clone(authors), func(author string) bool {
			return !authorMatches(author, release.Contributors)
		})
	}
	if pending.Kind == NewRelease && release.FromProduct && r.excludesTitle(release.Title) {
		if !pending.NotificationReady || len(authors) == 0 {
			return false, nil
		}
		tracked, err := r.authors.Authors(ctx)
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(tracked, func(author book.Author) bool {
			return slices.Contains(authors, author.Name)
		}), nil
	}
	_, persisted := r.journal.state.Pending[pending.Kindle.Book.ASIN]
	trackWrites := persisted && pending.canRefreshUpcoming()
	latest := release.latestRelease()
	var tracked bool
	for _, author := range authors {
		key := [2]string{pending.Kindle.Book.ASIN, author}
		history := pending.AuthorReleaseWrites[author]
		var baseline *storage.AuthorRelease
		if run != nil && !persisted {
			if handled, exists := run.handled[key]; exists {
				history = handled.history
				previous := handled.release.latestRelease()
				baseline = &previous
			}
		}
		var recordWrites func([]storage.AuthorReleaseWrite) (func(error) error, error)
		if trackWrites {
			recordWrites = func(writes []storage.AuthorReleaseWrite) (func(error) error, error) {
				previous := pending.AuthorReleaseWrites
				history := slices.Clone(previous[author])
				for _, write := range writes {
					if !slices.ContainsFunc(history, func(previous storage.AuthorReleaseWrite) bool { return sameAuthorWrite(previous, write) }) {
						history = append(history, write)
					}
				}
				if len(history) == len(previous[author]) {
					return nil, nil
				}
				byAuthor := make(map[string][]storage.AuthorReleaseWrite, len(pending.AuthorReleaseWrites)+1)
				maps.Copy(byAuthor, pending.AuthorReleaseWrites)
				byAuthor[author] = history
				proposed := *pending
				proposed.AuthorReleaseWrites = byAuthor
				before := r.journal.state
				if err := r.journal.prepareRequest(ctx, proposed.save, authorRequestArmed); err != nil {
					r.journal.state = before
					return nil, err
				}
				return func(putErr error) error {
					if err := r.journal.finishAuthorRequest(putErr, before); err != nil {
						return err
					}
					if putErr == nil {
						pending.AuthorReleaseWrites = byAuthor
					}
					return nil
				}, nil
			}
		} else if run != nil && !persisted {
			recordWrites = func(writes []storage.AuthorReleaseWrite) (func(error) error, error) {
				return func(putErr error) error {
					if putErr == nil {
						history = append(slices.Clone(history), writes...)
					}
					return nil
				}, nil
			}
		}
		_, exists, err := r.authors.ApplyLatestReleaseWithHistory(ctx, author, latest, history, baseline, recordWrites)
		if err != nil {
			return false, err
		}
		tracked = tracked || exists
		if run != nil {
			if persisted {
				history = pending.AuthorReleaseWrites[author]
			}
			run.handled[key] = handledAuthorRelease{release: release, history: history}
		}
	}
	return tracked, nil
}

func (release candidateAuthorRelease) latestRelease() storage.AuthorRelease {
	return storage.AuthorRelease{Date: release.Date, Title: release.Title, URL: release.URL}
}

func (r *Runner) updatePaperAuthors(ctx context.Context, pending candidateWork, queued bool) error {
	if _, err := r.applyCandidateAuthors(ctx, &pending, nil); err != nil {
		return err
	}
	asin := pending.Kindle.Book.ASIN
	return r.journal.update(func(state *candidateState) {
		if !queued {
			pending.AuthorsApplied = true
			pending.save(state)
		}
		delete(state.AuthorUpdates, asin)
	})
}

func (r *Runner) finishStaleCandidate(ctx context.Context, pending candidateWork) error {
	asin := pending.Kindle.Book.ASIN
	seen := pending.UpcomingSaved
	if !seen && pending.UpcomingRevision != "" {
		_, exists, err := r.upcoming.Record(ctx, asin)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("cannot verify prior Upcoming write for %s", asin)
		}
		seen = exists
	}
	return r.finishCandidate(asin, seen)
}

func (r *Runner) saveUpcoming(ctx context.Context, pending *candidateWork) error {
	if pending.UpcomingSaved {
		return nil
	}
	asin := pending.Kindle.Book.ASIN
	current, exists, err := r.upcoming.Record(ctx, asin)
	if err != nil {
		return err
	}
	if exists {
		pending.UpcomingSaved = true
		pending.Notify = pending.Notify && pending.UpcomingRevision != "" && current.Matches(pending.Kindle)
		return r.savePending(*pending)
	}
	if pending.UpcomingRevision != "" {
		return fmt.Errorf("cannot verify prior Upcoming write for %s", asin)
	}
	writeAttempted := false
	inserted, putErr := r.upcoming.InsertIfMissingWithWrite(ctx, pending.Kindle.Book, func(revision string, put func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pending.UpcomingRevision = revision
		if err := r.journal.updateBeforeRequest(ctx, pending.save); err != nil {
			pending.UpcomingRevision = ""
			return err
		}
		if err := ctx.Err(); err != nil {
			pending.UpcomingRevision = ""
			return errors.Join(err, r.journal.abortBeforeRequest())
		}
		writeAttempted = true
		err := put()
		if errors.Is(err, storage.ErrPreconditionFailed) || errors.Is(err, storage.ErrWriteRejected) {
			pending.UpcomingRevision = ""
			writeAttempted = false
			if journalErr := r.journal.abortBeforeRequest(); journalErr != nil {
				return fmt.Errorf("restore candidate after rejected Upcoming write (%v): %w", err, journalErr)
			}
		}
		return err
	})
	if putErr != nil {
		if !writeAttempted || pending.UpcomingRevision == "" {
			return putErr
		}
		stored, exists, err := r.upcoming.Record(ctx, asin)
		if err != nil || !exists {
			return errors.Join(putErr, err)
		}
		if !stored.Matches(pending.Kindle) {
			return putErr
		}
		r.logger.InfoContext(ctx, "candidate_upcoming_write_confirmed", "asin", asin, "error", putErr)
		inserted = true
	}
	pending.UpcomingSaved = true
	pending.Notify = pending.Notify && inserted
	return r.savePending(*pending)
}

func (r *Runner) finishCandidate(asin string, seen bool) error {
	return r.journal.update(func(state *candidateState) {
		pending, exists := state.Pending[asin]
		if exists && pending.Kind == PaperToKindle &&
			!pending.AuthorsApplied && len(pending.authors()) > 0 {
			state.AuthorUpdates[asin] = pending
		}
		delete(state.Pending, asin)
		for author := range pending.AuthorReleaseWrites {
			if !slices.ContainsFunc(slices.Collect(maps.Values(state.Pending)), func(other candidateWork) bool {
				return len(other.AuthorReleaseWrites[author]) > 0
			}) {
				for rejectedASIN, rejected := range state.RejectedContributors {
					if len(rejected[author]) > 0 {
						remaining := maps.Clone(rejected)
						remaining[author] = nil
						state.RejectedContributors[rejectedASIN] = remaining
					}
				}
			}
		}
		if seen {
			state.Seen[asin] = true
		}
	})
}

func (r *Runner) sendCandidate(ctx context.Context, pending candidateWork) error {
	asin := pending.Kindle.Book.ASIN
	latest, exists, err := r.upcoming.Book(ctx, asin)
	if err != nil {
		return err
	}
	if !exists || latest.Title == "" || !latest.CurrentPrice.Valid() ||
		(pending.Paper != nil && !sameReleaseDay(latest.ReleaseDate, pending.Kindle.Book.ReleaseDate)) ||
		(pending.Paper == nil && (!releaseDayJST(latest.ReleaseDate).After(r.now()) || r.excludesTitle(latest.Title))) {
		return r.finishCandidate(asin, true)
	}
	if pending.Paper != nil {
		paper, exists, err := r.currentMatchedPaper(ctx, pending)
		if err != nil {
			return err
		}
		if !exists {
			return r.finishCandidate(asin, true)
		}
		if err := r.rememberPaperMatch(paper, pending.PaperOtherSources, latest); err != nil {
			return err
		}
		pending.Paper = &paper
	}
	message := candidateNotification(pending, latest)
	pending.NotificationStarted = true
	if err := r.journal.updateBeforeRequest(ctx, pending.save); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, r.journal.abortBeforeRequest())
	}
	if err := r.notify.Notify(context.WithoutCancel(ctx), message); err != nil {
		r.logger.ErrorContext(ctx, "candidate_notification_failed", "asin", asin, "error", err)
	}
	return r.finishCandidate(asin, true)
}

func candidateNotification(pending candidateWork, kindle book.KindleBook) string {
	if pending.Paper == nil {
		return fmt.Sprintf("📚 新刊予定があります: %s\n作者: %s\n発売日: %s\nASIN: %s\n%s",
			kindle.Title, pending.Author, kindle.ReleaseDate.Format(time.DateOnly), kindle.ASIN, kindle.URL)
	}
	paper := pending.Paper.Book
	paperLine := "📕 紙書籍(価格取得不可): " + paper.URL
	if paper.CurrentPrice.Valid() {
		paperLine = fmt.Sprintf("📕 紙書籍(%.0f円): %s", paper.CurrentPrice.Yen(), paper.URL)
	}
	return fmt.Sprintf("📚 新刊予定があります: %s\n%s\n📱 電子書籍(%.0f円): %s",
		kindle.Title, paperLine, kindle.CurrentPrice.Yen(), kindle.URL)
}

func sameReleaseDay(a, b time.Time) bool {
	return a.In(jst).Format(time.DateOnly) == b.In(jst).Format(time.DateOnly)
}
