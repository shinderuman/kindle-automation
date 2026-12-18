package checks

import (
	"context"
	"fmt"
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

func (r *Runner) resumeCandidates(ctx context.Context, kind Kind, authors []string) (map[string]bool, []error) {
	resumed := make(map[string]bool)
	var failures []error
	for asin, pending := range r.journal.state.Pending {
		if pending.Kind != kind {
			continue
		}
		if pending.Paper != nil {
			resumed[pending.Paper.Book.ASIN] = true
		} else {
			pending.Authors = slices.DeleteFunc(slices.Clone(pending.Authors), func(name string) bool {
				return !slices.Contains(authors, name)
			})
			if len(pending.Authors) == 0 {
				if err := r.journal.update(func(state *candidateState) { delete(state.Pending, asin) }); err != nil {
					failures = append(failures, err)
				}
				continue
			}
		}
		if err := r.completeCandidate(ctx, asin, pending); err != nil {
			failures = append(failures, fmt.Errorf("resume %s: %w", asin, err))
		}
	}
	return resumed, failures
}

func (r *Runner) saveCandidate(ctx context.Context, kindle book.KindleBook, pending candidateWork) error {
	asin := kindle.ASIN
	if _, exists := r.journal.state.Pending[asin]; exists {
		return nil
	}
	inserted, err := r.upcoming.InsertIfMissing(ctx, kindle)
	if err != nil {
		return err
	}
	pending.Notify = inserted
	return r.startCandidate(ctx, asin, pending)
}

func (r *Runner) startCandidate(ctx context.Context, asin string, pending candidateWork) error {
	if err := r.journal.update(func(state *candidateState) { state.Pending[asin] = pending }); err != nil {
		return err
	}
	return r.completeCandidate(ctx, asin, pending)
}

func (r *Runner) completeCandidate(ctx context.Context, asin string, pending candidateWork) error {
	kindle, exists, err := r.upcoming.Book(ctx, asin)
	if err != nil {
		return err
	}
	if !exists {
		return r.finishCandidate(asin, nil, kindle)
	}
	if pending.Paper != nil {
		paper, exists, err := r.paper.Record(ctx, pending.Paper.Book.ASIN)
		if err != nil {
			return err
		}
		if !exists || !paper.Matches(*pending.Paper) ||
			!sameReleaseDay(paper.Book.ReleaseDate, kindle.ReleaseDate) {
			return r.finishCandidate(asin, nil, kindle)
		}
	} else if !releaseDayJST(kindle.ReleaseDate).After(r.now()) || r.excludesTitle(kindle.Title) {
		return r.finishCandidate(asin, nil, kindle)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	inserted, err := r.notified.InsertIfMissing(ctx, kindle)
	if err != nil {
		return err
	}
	if inserted && pending.Notify {
		if err := r.notify.Notify(context.WithoutCancel(ctx), candidateNotification(pending, kindle)); err != nil {
			r.logger.ErrorContext(ctx, "candidate_notification_failed", "asin", asin, "error", err)
		}
	}
	return r.finishCandidate(asin, pending.Paper, kindle)
}

func (r *Runner) finishCandidate(asin string, paper *storage.BookRecord, kindle book.KindleBook) error {
	return r.journal.update(func(state *candidateState) {
		delete(state.Pending, asin)
		state.Seen[asin] = true
		if paper != nil {
			state.PaperMatches[paper.Book.ASIN] = paperMatch{Source: *paper, KindleASIN: asin, ReleaseDate: kindle.ReleaseDate}
		}
	})
}

func candidateNotification(pending candidateWork, kindle book.KindleBook) string {
	if pending.Paper == nil {
		return fmt.Sprintf("📚 新刊予定があります: %s\n作者: %s\n発売日: %s\nASIN: %s\n%s",
			kindle.Title, pending.Authors[0], kindle.ReleaseDate.Format(time.DateOnly), kindle.ASIN, kindle.URL)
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
