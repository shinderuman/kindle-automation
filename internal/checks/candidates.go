package checks

import (
	"context"
	"time"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

func (r *Runner) saveCandidate(ctx context.Context, kindle book.KindleBook) (book.KindleBook, bool, error) {
	if _, err := r.upcoming.InsertIfMissing(ctx, kindle); err != nil {
		return book.KindleBook{}, false, err
	}
	saved, exists, err := r.upcoming.Book(ctx, kindle.ASIN)
	if err != nil {
		return book.KindleBook{}, false, err
	}
	if !exists {
		return book.KindleBook{}, false, storage.ErrTargetRemoved
	}
	inserted, err := r.notified.InsertIfMissing(ctx, saved)
	return saved, inserted, err
}

func (r *Runner) notifyCandidate(ctx context.Context, asin, message string) {
	if err := r.notify.Notify(ctx, message); err != nil {
		r.logger.ErrorContext(ctx, "candidate_notification_failed", "asin", asin, "error", err)
	}
}

func sameReleaseDay(a, b time.Time) bool {
	return a.In(jst).Format(time.DateOnly) == b.In(jst).Format(time.DateOnly)
}
