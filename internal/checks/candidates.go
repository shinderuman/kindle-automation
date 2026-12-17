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
			delete(state.ObservedUpcoming, asin)
			state.Seen[asin] = true
		}
	})
}

func (r *Runner) resumeCandidates(ctx context.Context, kind Kind, run *newReleaseRun) (map[string]bool, []error) {
	resumedPaper := make(map[string]bool)
	var failures []error
	if kind == NewRelease {
		if err := r.resolveAuthorRestore(ctx); err != nil {
			return resumedPaper, []error{err}
		}
		run.completed = maps.Clone(r.journal.state.CompletedAuthorWrites)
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
	if resume && pending.Kind == PaperToKindle {
		matched, err := r.resumeSavedPaperAlternative(ctx, pending)
		if err != nil {
			return err
		}
		if matched {
			return r.finishCandidate(asin, false)
		}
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
			if pending.Notify {
				pending.Paper = &latest
				if err := r.savePending(pending); err != nil {
					return err
				}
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
		if errors.Is(err, errSavedAlternative) {
			return r.finishCandidate(asin, false)
		}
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
	if err := r.resolveAuthorRestore(ctx); err != nil {
		return err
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
		var revision string
		for author := range previous {
			if _, denied := rejected[author]; denied || !hasPendingRestore(r.journal.state.ConsumedAuthorRestores[author]) {
				continue
			}
			var err error
			revision, err = r.authors.RestoreRevision(ctx)
			if err != nil {
				return err
			}
			break
		}
		if err := r.journal.update(func(state *candidateState) {
			if revision != "" {
				for author, history := range previous {
					if _, denied := rejected[author]; !denied {
						state.cancelUnappliedRestore(author, history, revision)
					}
				}
			}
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
			if err := r.retryAuthorRestores(ctx, author); err != nil {
				return err
			}
			if err := r.restoreRejectedAuthor(ctx, author, false); err != nil {
				return err
			}
		}
	}
	return nil
}

const unconfirmedRestore = "unconfirmed"

func hasPendingRestore(receipts map[string]string) bool {
	for _, revision := range receipts {
		if revision != "" && revision != unconfirmedRestore {
			return true
		}
	}
	return false
}

func (state *candidateState) cancelUnappliedRestore(author string, history []storage.AuthorReleaseWrite, revision string) {
	used := maps.Clone(state.ConsumedAuthorRestores[author])
	for _, write := range history {
		if used[write.After] == revision {
			delete(used, write.After)
		}
		for _, alias := range state.AuthorRestoreAliases[author] {
			if alias.Predecessor == write.After && used[alias.Write.After] == revision {
				delete(used, alias.Write.After)
			}
		}
	}
	if len(used) == 0 {
		delete(state.ConsumedAuthorRestores, author)
	} else {
		state.ConsumedAuthorRestores[author] = used
	}
	if attempt := state.RestoreAttempt; attempt != nil && attempt.Author == author &&
		!slices.ContainsFunc(attempt.Digests, func(digest string) bool { return used[digest] == attempt.Revision }) {
		state.RestoreAttempt = nil
	}
}

func (r *Runner) resolveAuthorRestore(ctx context.Context) error {
	attempt := r.journal.state.RestoreAttempt
	if attempt == nil {
		return nil
	}
	snapshot, err := r.authors.RestoreStatus(ctx)
	if err != nil {
		return err
	}
	return r.reconcileAuthorRestore(ctx, attempt, snapshot)
}

func (r *Runner) reconcileAuthorRestore(ctx context.Context, attempt *authorRestoreAttempt, snapshot storage.AuthorRestoreSnapshot) error {
	revision := snapshot.Revision
	if snapshot.RestoreID != "" && snapshot.RestoreID == attempt.ID {
		return r.journal.confirmRestore()
	}
	r.logger.WarnContext(ctx, "author_restore_unconfirmed", "author", attempt.Author)
	if revision != "" && revision == attempt.Revision {
		return nil
	}
	return r.journal.update(func(state *candidateState) {
		state.recordAuthorRestores(attempt.Author, slices.Concat(attempt.Digests, attempt.Results), unconfirmedRestore)
		state.RestoreAttempt = nil
	})
}

func (r *Runner) retryAuthorRestores(ctx context.Context, except string) error {
	if err := r.resolveAuthorRestore(ctx); err != nil {
		return err
	}
	for _, author := range slices.Sorted(maps.Keys(r.journal.state.ConsumedAuthorRestores)) {
		if author != except && hasPendingRestore(r.journal.state.ConsumedAuthorRestores[author]) {
			if err := r.restoreRejectedAuthor(ctx, author, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) restoreRejectedAuthor(ctx context.Context, author string, retryOnly bool) error {
	history := r.rejectedAuthorWrites(author)
	if len(history) == 0 {
		return nil
	}
	var retained [][]storage.AuthorReleaseWrite
	for _, writes := range r.journal.state.CompletedAuthorWrites[author] {
		retained = append(retained, writes.Writes)
	}
	for asin, pending := range r.journal.state.Pending {
		if _, rejected := r.journal.state.RejectedContributors[asin][author]; !rejected {
			retained = append(retained, pending.AuthorReleaseWrites[author])
		}
	}
	return r.authors.RestoreLatestReleaseWithReceipt(ctx, author, storage.AuthorReleaseRestore{
		Retained: retained, RetryOnly: retryOnly, History: history, Previous: r.journal.state.ConsumedAuthorRestores[author], Aliases: r.journal.state.AuthorRestoreAliases[author],
		Reconcile: func(snapshot storage.AuthorRestoreSnapshot) (map[string]string, storage.AuthorReleaseAliases, error) {
			if attempt := r.journal.state.RestoreAttempt; attempt != nil && attempt.Author == author {
				if err := r.reconcileAuthorRestore(ctx, attempt, snapshot); err != nil {
					return nil, nil, err
				}
			}
			return r.journal.state.ConsumedAuthorRestores[author], r.journal.state.AuthorRestoreAliases[author], nil
		},
		Record: func(digests, results []string, aliases []storage.AuthorReleaseAlias, revision, requestID string) (func(error) error, error) {

			if err := r.journal.updateBeforeRequest(ctx, func(state *candidateState) {
				state.RestoreAttempt = &authorRestoreAttempt{ID: requestID, Author: author, Digests: digests, Results: results, Revision: revision, Aliases: aliases}
				if revision == "" {
					revision = unconfirmedRestore
				}
				state.recordAuthorRestores(author, digests, revision)
			}); err != nil {
				return nil, err
			}
			return func(putErr error) error {
				switch {
				case putErr == nil:
					return r.journal.confirmRestore()
				case errors.Is(putErr, storage.ErrPreconditionFailed), errors.Is(putErr, storage.ErrWriteRejected):
					return r.journal.abortBeforeRequest()
				}
				return r.resolveAuthorRestore(ctx)
			}, nil
		},
	})
}

func (r *Runner) rejectedAuthorWrites(author string) []storage.AuthorReleaseWrite {
	var history []storage.AuthorReleaseWrite
	for _, key := range slices.Sorted(maps.Keys(r.journal.state.RejectedContributors)) {
		history = append(history, r.journal.state.RejectedContributors[key][author]...)
	}
	return history
}

func (state *candidateState) recordAuthorRestores(author string, digests []string, revision string) {
	used := make(map[string]string, len(state.ConsumedAuthorRestores[author])+len(digests))
	maps.Copy(used, state.ConsumedAuthorRestores[author])
	for _, digest := range digests {
		used[digest] = revision
	}
	state.ConsumedAuthorRestores[author] = used
}

func appendAuthorWrites(history, writes []storage.AuthorReleaseWrite) []storage.AuthorReleaseWrite {
	for _, write := range writes {
		if write.Before != write.After {
			for i, previous := range history {
				if slices.Contains(previous.Returned, write.Before) {
					history[i].Returned = slices.DeleteFunc(slices.Clone(previous.Returned), func(digest string) bool { return digest == write.Before })
				}
				if previous.Superseded || previous.After != write.Before || previous.Separate != write.Separate {
					continue
				}
				history[i].Superseded = true
				history[i].Returned = write.Returned
				if write.Separate {
					break
				}
			}
		}
		if write.After == "" {
			continue
		}
		if write.Separate || !slices.ContainsFunc(history, func(previous storage.AuthorReleaseWrite) bool { return sameAuthorWrite(previous, write) }) {
			history = append(history, write)
		}
	}
	return history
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
	trackWrites := persisted && pending.Kind == NewRelease
	latest := release.latestRelease()
	var tracked bool
	for _, author := range authors {
		if err := r.retryAuthorRestores(ctx, ""); err != nil {
			return false, err
		}
		key := [2]string{pending.Kindle.Book.ASIN, author}
		history := pending.AuthorReleaseWrites[author]
		var baseline *storage.AuthorRelease
		baselineRows := pending.AuthorObservations[author]
		var observed map[string]int
		var otherWorks [][]storage.AuthorReleaseWrite
		var completed completedAuthorHistory
		var observeOnly bool
		var seenRelease *storage.SeenAuthorRelease
		var matched []string
		if prior, seen := r.journal.state.SeenAuthors[key[0]][author]; seen {
			if persisted {
				prior.Before = nil
			}
			seenRelease = &prior
		}
		if run != nil && !persisted {
			var found bool
			completed, found = r.journal.state.CompletedAuthorWrites[author][key[0]]
			if !found {
				completed, found = run.completed[author][key[0]]
			}
			if completed.Verified && !release.FromProduct {
				run.handled[key] = handledAuthorRelease{release: release, history: completed.Writes, observed: completed.Observed}
				continue
			}
			history, baselineRows = completed.Writes, completed.Observed
			if handled, exists := run.handled[key]; exists {
				history = handled.history
				previous := handled.release.latestRelease()
				baseline = &previous
				baselineRows = handled.observed
			}
			observeOnly = seenRelease != nil && !release.FromProduct && !found && len(history) == 0
		}
		if run != nil && len(history) == 0 && baselineRows == nil {
			observed = make(map[string]int)
		}
		hasAliases := len(r.journal.state.AuthorRestoreAliases[author]) > 0
		if len(history) > 0 || persisted || hasAliases || baselineRows != nil || r.journal.state.tracksAuthor(author) {
			byASIN := make(map[string][]storage.AuthorReleaseWrite)
			if run != nil && !persisted {
				for asin, entry := range run.completed[author] {
					byASIN[asin] = entry.Writes
				}
			}
			for asin, entry := range r.journal.state.CompletedAuthorWrites[author] {
				byASIN[asin] = entry.Writes
			}
			if run != nil {
				for otherKey, other := range run.handled {
					if otherKey[1] == author && len(other.history) > 0 {
						byASIN[otherKey[0]] = other.history
					}
				}
			}
			for asin, other := range r.journal.state.Pending {
				if writes := other.AuthorReleaseWrites[author]; len(writes) > 0 {
					byASIN[asin] = writes
				}
			}
			for _, asin := range slices.Sorted(maps.Keys(byASIN)) {
				if asin != key[0] {
					otherWorks = append(otherWorks, byASIN[asin])
				}
			}
		}
		var recordWrites func([]storage.AuthorReleaseWrite) (func(error) error, error)
		if trackWrites {
			recordWrites = func(writes []storage.AuthorReleaseWrite) (func(error) error, error) {
				previous := pending.AuthorReleaseWrites
				consumed := r.journal.state.ConsumedAuthorRestores[author]
				previousAliases := r.journal.state.AuthorRestoreAliases[author]
				remainingAliases := slices.DeleteFunc(slices.Clone(previousAliases), func(alias storage.AuthorReleaseAlias) bool {
					ownedByCandidate := slices.ContainsFunc(previous[author], func(write storage.AuthorReleaseWrite) bool {
						return write.After == alias.Predecessor
					})
					return slices.ContainsFunc(writes, func(write storage.AuthorReleaseWrite) bool {
						return write.After == alias.Predecessor || write.After == alias.Write.After ||
							ownedByCandidate && write.Separate && write.Before == alias.Write.After
					})
				})
				history := slices.Clone(previous[author])
				reopened := false
				for _, write := range writes {
					if _, ok := consumed[write.After]; ok {
						reopened = true
						break
					}
				}
				if reopened {
					history = slices.DeleteFunc(history, func(previous storage.AuthorReleaseWrite) bool {
						_, attempted := consumed[previous.After]
						return attempted && slices.ContainsFunc(writes, func(write storage.AuthorReleaseWrite) bool {
							return previous.After == write.After
						})
					})
				}
				history = appendAuthorWrites(history, writes)
				if slices.EqualFunc(history, previous[author], sameAuthorWrite) && !reopened && len(remainingAliases) == len(previousAliases) {
					return nil, nil
				}
				byAuthor := make(map[string][]storage.AuthorReleaseWrite, len(pending.AuthorReleaseWrites)+1)
				maps.Copy(byAuthor, pending.AuthorReleaseWrites)
				byAuthor[author] = history
				proposed := *pending
				proposed.AuthorReleaseWrites = byAuthor
				if baselineRows == nil && len(previous[author]) == 0 && len(observed) > 0 {
					proposed.AuthorObservations = make(map[string]map[string]int)
					maps.Copy(proposed.AuthorObservations, pending.AuthorObservations)
					proposed.AuthorObservations[author] = maps.Clone(observed)
				}
				before := r.journal.state
				if err := r.journal.prepareRequest(ctx, func(state *candidateState) {
					proposed.save(state)
					state.rememberAuthor(key[0], author, release, writes)
					if len(remainingAliases) != len(previousAliases) {
						state.AuthorRestoreAliases[author] = remainingAliases
					}
					if reopened {
						used := maps.Clone(state.ConsumedAuthorRestores[author])
						for _, write := range writes {
							delete(used, write.After)
						}
						state.ConsumedAuthorRestores[author] = used
					}
				}, authorRequestArmed); err != nil {
					r.journal.state = before
					return nil, err
				}
				return func(putErr error) error {
					if err := r.journal.finishAuthorRequest(putErr, before); err != nil {
						return err
					}
					if putErr == nil {
						pending.AuthorReleaseWrites = byAuthor
						pending.AuthorObservations = proposed.AuthorObservations
					}
					return nil
				}, nil
			}
		} else if run != nil {
			recordWrites = func(writes []storage.AuthorReleaseWrite) (func(error) error, error) {
				next := appendAuthorWrites(slices.Clone(history), writes)
				track := r.journal.state.tracksAuthor(author)
				persist := track || r.journal.state.Seen[key[0]]
				before := r.journal.state
				if persist {
					if err := r.journal.prepareRequest(ctx, func(state *candidateState) {
						rows := baselineRows
						if rows == nil {
							rows = maps.Clone(observed)
						}
						if track {
							state.rememberCompletedAuthor(author, key[0], completedAuthorHistory{Writes: next, Observed: rows, Verified: release.FromProduct})
						}
						if state.Seen[key[0]] {
							state.rememberAuthor(key[0], author, release, writes)
						}
					}, authorRequestArmed); err != nil {
						r.journal.state = before
						return nil, err
					}
				}
				return func(putErr error) error {
					if persist {
						if err := r.journal.finishAuthorRequest(putErr, before); err != nil {
							return err
						}
					}
					if putErr == nil {
						history = next
					}
					return nil
				}, nil
			}
		}
		_, exists, err := r.authors.ApplyAuthorRelease(ctx, author, latest, storage.AuthorReleaseUpdate{
			ObserveOnly: observeOnly, Seen: seenRelease, Matched: &matched,
			SearchCard: !persisted && !release.FromProduct,
			History:    history, OtherWorks: otherWorks, Baseline: baseline, BaselineRows: baselineRows, Observed: observed,
			Consumed: r.journal.state.ConsumedAuthorRestores[author], Aliases: r.journal.state.AuthorRestoreAliases[author],
			Rejected: r.rejectedAuthorWrites(author), RecordWrites: recordWrites,
		})
		if err != nil {
			return false, err
		}
		tracked = tracked || exists
		if run != nil {
			if trackWrites {
				history = pending.AuthorReleaseWrites[author]
			}
			if baselineRows != nil {
				observed = baselineRows
			}
			if persisted && len(history) == 0 && baselineRows == nil {
				observations := make(map[string]map[string]int)
				maps.Copy(observations, pending.AuthorObservations)
				pending.AuthorObservations = observations
				pending.AuthorObservations[author] = observed
				if err := r.savePending(*pending); err != nil {
					return false, err
				}
			}
			if !observeOnly && exists && release.FromProduct {
				entry := completedAuthorHistory{Writes: history, Observed: observed, Verified: release.FromProduct}
				if err := r.journal.recordVerifiedAuthor(key[0], author, entry, matched); err != nil {
					return false, err
				}
			}
			run.handled[key] = handledAuthorRelease{release: release, history: history, observed: observed}
		}
	}
	return tracked, nil
}

func (j *CandidateJournal) recordVerifiedAuthor(asin, author string, entry completedAuthorHistory, matched []string) error {
	prior, checked := j.state.SeenAuthors[asin][author]
	_, pending := j.state.Pending[asin]
	remember := (j.state.Seen[asin] || pending && len(matched) > 0) && (!checked || slices.ContainsFunc(matched, func(id string) bool {
		return !slices.Contains(prior.Matched, id)
	}))
	track := !pending && (len(entry.Writes) > 0 || len(entry.Observed) > 0) &&
		j.state.tracksAuthor(author) && !j.state.CompletedAuthorWrites[author][asin].Verified
	if !remember && !track {
		return nil
	}
	return j.update(func(state *candidateState) {
		if remember {
			state.rememberAuthor(asin, author, candidateAuthorRelease{}, nil, matched...)
		}
		if track {
			state.rememberCompletedAuthor(author, asin, entry)
		}
	})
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
	if pending.canRefreshUpcoming() && len(pending.AuthorReleaseWrites) > 0 {
		if err := r.retryAuthorRestores(ctx, ""); err != nil {
			return err
		}
	}
	asin := pending.Kindle.Book.ASIN
	seen := pending.UpcomingSaved || r.journal.state.Seen[asin]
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

func (r *Runner) observeUpcoming(records []storage.BookRecord) error {
	if r.journal == nil {
		return nil
	}
	var observed []string
	for _, record := range records {
		asin := record.Book.ASIN
		if asin != "" && !r.journal.state.Seen[asin] && !r.journal.state.ObservedUpcoming[asin] {
			observed = append(observed, asin)
		}
	}
	if len(observed) == 0 {
		return nil
	}
	return r.journal.update(func(state *candidateState) {
		for _, asin := range observed {
			state.ObservedUpcoming[asin] = true
		}
	})
}

var errSavedAlternative = errors.New("saved paper alternative selected")
var errUpcomingObserved = errors.New("upcoming entry already observed")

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
	if r.journal.state.Seen[asin] || r.journal.state.ObservedUpcoming[asin] {
		return nil
	}
	if pending.UpcomingRevision != "" {
		return fmt.Errorf("cannot verify prior Upcoming write for %s", asin)
	}
	writeAttempted := false
	inserted, putErr := r.upcoming.InsertIfMissingWithWrite(ctx, pending.Kindle.Book, func(revision string, put func() error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(pending.PaperAlternatives) > 0 {
			matched, err := r.resumeSavedPaperAlternative(ctx, *pending)
			if err != nil {
				return err
			}
			if matched {
				return errSavedAlternative
			}
		}
		if r.journal.state.Seen[asin] || r.journal.state.ObservedUpcoming[asin] {
			return errUpcomingObserved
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
	if errors.Is(putErr, errUpcomingObserved) {
		inserted = false
	} else if putErr != nil {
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

func (state *candidateState) tracksAuthor(author string) bool {
	for _, other := range state.Pending {
		if len(other.AuthorReleaseWrites[author]) > 0 || other.AuthorObservations[author] != nil {
			return true
		}
	}
	return false
}

func (state *candidateState) rememberCompletedAuthor(author, asin string, entry completedAuthorHistory) {
	completed := make(map[string]completedAuthorHistory, len(state.CompletedAuthorWrites[author])+1)
	maps.Copy(completed, state.CompletedAuthorWrites[author])
	completed[asin] = entry
	state.CompletedAuthorWrites[author] = completed
}

func (state *candidateState) rememberAuthor(asin, author string, release candidateAuthorRelease, writes []storage.AuthorReleaseWrite, matched ...string) {
	authors := make(map[string]storage.SeenAuthorRelease, len(state.SeenAuthors[asin])+1)
	maps.Copy(authors, state.SeenAuthors[asin])
	applied := authors[author]
	applied.Before = slices.Clone(applied.Before)
	applied.Matched = slices.Clone(applied.Matched)
	for _, write := range writes {
		if len(write.Returned) > 0 {
			applied.Before = slices.DeleteFunc(applied.Before, func(digest string) bool {
				return slices.Contains(write.Returned, digest)
			})
		}
		if write.After == "" {
			continue
		}
		applied.Version = release.latestRelease()
		matched = append(matched, write.After)
		if !slices.Contains(applied.Before, write.Before) {
			applied.Before = append(applied.Before, write.Before)
		}
	}
	for _, id := range matched {
		if !slices.Contains(applied.Matched, id) {
			applied.Matched = append(applied.Matched, id)
		}
	}
	authors[author] = applied
	state.SeenAuthors[asin] = authors
}

func (r *Runner) finishCandidate(asin string, seen bool) error {
	return r.journal.update(func(state *candidateState) {
		pending, exists := state.Pending[asin]
		if exists && pending.Kind == PaperToKindle &&
			!pending.AuthorsApplied && len(pending.authors()) > 0 {
			state.AuthorUpdates[asin] = pending
		}
		delete(state.Pending, asin)
		if !seen {
			delete(state.SeenAuthors, asin)
		}
		authors := make(map[string]bool)
		for author := range pending.AuthorReleaseWrites {
			authors[author] = true
		}
		for author := range pending.AuthorObservations {
			authors[author] = true
		}
		for author := range authors {
			writes := pending.AuthorReleaseWrites[author]
			_, rejected := state.RejectedContributors[asin][author]
			remember := seen && !rejected && (len(writes) > 0 || pending.authorRelease().FromProduct)
			if _, recorded := state.SeenAuthors[asin][author]; recorded && rejected {
				remaining := maps.Clone(state.SeenAuthors[asin])
				delete(remaining, author)
				state.SeenAuthors[asin] = remaining
			} else if remember && !recorded {
				state.rememberAuthor(asin, author, candidateAuthorRelease{}, nil)
			}
			if state.tracksAuthor(author) {
				if remember {
					state.rememberCompletedAuthor(author, asin, completedAuthorHistory{Writes: writes, Observed: pending.AuthorObservations[author], Verified: pending.authorRelease().FromProduct})
				}
			} else {
				delete(state.CompletedAuthorWrites, author)
				delete(state.ConsumedAuthorRestores, author)
				delete(state.AuthorRestoreAliases, author)
				if attempt := state.RestoreAttempt; attempt != nil && attempt.Author == author {
					state.RestoreAttempt = nil
				}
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
			delete(state.ObservedUpcoming, asin)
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
