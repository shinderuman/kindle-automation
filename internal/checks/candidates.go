package checks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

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

func (r *Runner) resumeCandidates(ctx context.Context, kind Kind) (map[string]bool, []error) {
	resumedPaper := make(map[string]bool)
	var failures []error
	for _, asin := range slices.Sorted(maps.Keys(r.journal.state.Pending)) {
		pending := r.journal.state.Pending[asin]
		if pending.Kind == kind {
			if pending.Paper != nil {
				resumedPaper[pending.Paper.Book.ASIN] = true
			}
			if err := r.completeCandidate(ctx, pending, true); err != nil {
				failures = append(failures, fmt.Errorf("resume %s: %w", asin, err))
			}
		}
	}
	return resumedPaper, failures
}

func (r *Runner) startCandidate(ctx context.Context, pending candidateWork) error {
	asin := pending.Kindle.Book.ASIN
	if current, exists := r.journal.state.Pending[asin]; exists {
		if pending.Author == "" {
			return nil
		}
		coauthors := slices.Clone(current.Coauthors)
		for _, author := range pending.authors() {
			if author != "" && author != current.Author && !slices.Contains(coauthors, author) {
				coauthors = append(coauthors, author)
			}
		}
		release := pending.authorRelease()
		previous := current.authorRelease()
		metadataChanged := (!previous.FromProduct || release.FromProduct) &&
			(!release.Date.Equal(previous.Date) || release.Title != previous.Title || release.URL != previous.URL ||
				release.FromProduct != previous.FromProduct)
		if len(coauthors) == len(current.Coauthors) && !metadataChanged {
			return nil
		}
		current.Coauthors = coauthors
		if metadataChanged {
			current.AuthorRelease = &release
		}
		return r.savePending(current)
	}
	if err := r.savePending(pending); err != nil {
		return err
	}
	return r.completeCandidate(ctx, pending, false)
}

func (r *Runner) savePending(pending candidateWork) error {
	return r.journal.update(func(state *candidateState) { state.Pending[pending.Kindle.Book.ASIN] = pending })
}

func (r *Runner) completeCandidate(ctx context.Context, pending candidateWork, resume bool) error {
	bookRecord := pending.Kindle.Book
	asin := bookRecord.ASIN
	trackedAuthor, err := r.applyCandidateAuthors(ctx, pending)
	if err != nil {
		return err
	}
	if pending.NotificationStarted {
		r.logger.WarnContext(ctx, "candidate_notification_outcome_unknown", "asin", asin)
		return r.finishCandidate(asin, true)
	}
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
			latestDate := latest.Book.ReleaseDate
			if latestDate.IsZero() && checked.Book.ReleaseDate.IsZero() {
				latestDate = bookRecord.ReleaseDate
			}
			if !pending.UpcomingSaved || !sameReleaseDay(latestDate, bookRecord.ReleaseDate) {
				return r.finishStaleCandidate(ctx, pending)
			}
			pending.Paper = &latest
			if err := r.savePending(pending); err != nil {
				return err
			}
		}
	}
	if pending.Kind == NewRelease && (!trackedAuthor || !releaseDayJST(bookRecord.ReleaseDate).After(r.now())) {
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
		return r.finishCandidate(asin, true)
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

func (pending candidateWork) authorRelease() candidateAuthorRelease {
	if pending.AuthorRelease != nil {
		return *pending.AuthorRelease
	}
	b := pending.Kindle.Book
	return candidateAuthorRelease{Date: b.ReleaseDate, Title: b.Title, URL: book.CleanURL(b.URL)}
}

func (r *Runner) applyCandidateAuthors(ctx context.Context, pending candidateWork) (bool, error) {
	release := pending.authorRelease()
	var tracked bool
	for _, author := range pending.authors() {
		_, exists, err := r.authors.ApplyLatestRelease(ctx, author, release.Date, release.Title, release.URL)
		if err != nil {
			return false, err
		}
		tracked = tracked || exists
	}
	return tracked, nil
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
		if err := r.savePending(*pending); err != nil {
			pending.UpcomingRevision = ""
			return errors.Join(err, r.savePending(*pending))
		}
		writeAttempted = true
		err := put()
		if errors.Is(err, storage.ErrPreconditionFailed) || errors.Is(err, storage.ErrWriteRejected) {
			pending.UpcomingRevision = ""
			writeAttempted = false
			if journalErr := r.savePending(*pending); journalErr != nil {
				return journalErr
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
		delete(state.Pending, asin)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.journal.markNotificationStarted(pending); err != nil {
		return err
	}
	if err := r.notify.Notify(ctx, candidateNotification(pending, latest)); err != nil {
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
