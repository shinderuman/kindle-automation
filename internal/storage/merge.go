package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

const defaultMergeRetries = 3

var ErrTargetRemoved = errors.New("target removed")

func mutateBooks(ctx context.Context, store ObjectStore, key string, maxRetry int, mutate func([]BookRecord) ([]BookRecord, error)) error {
	return mutateBooksWithWrite(ctx, store, key, maxRetry, mutate, nil)
}

func mutateBooksWithWrite(ctx context.Context, store ObjectStore, key string, maxRetry int,
	mutate func([]BookRecord) ([]BookRecord, error), write func(string, func() error) error) error {
	_, err := mutateBooksReturningBody(ctx, store, key, maxRetry, mutate, write)
	return err
}

func mutateBooksReturningBody(ctx context.Context, store ObjectStore, key string, maxRetry int,
	mutate func([]BookRecord) ([]BookRecord, error), write func(string, func() error) error) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= maxRetry; attempt++ {
		obj, err := store.Get(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("get %s: %w", key, err)
		}
		records, err := DecodeBooks(obj.Body)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		next, err := mutate(records)
		if err != nil {
			return nil, err
		}
		next = dedupAndSortBookRecords(next)
		body, err := EncodeBooks(next)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", key, err)
		}
		if bytes.Equal(body, obj.Body) {
			return body, nil
		}
		var attempted bool
		var putErr error
		put := func() error {
			if !attempted {
				attempted = true
				putErr = store.Put(ctx, key, body, PutOptions{IfMatch: obj.ETag})
			}
			return putErr
		}
		if write == nil {
			err = put()
		} else {
			err = write(obj.revision(), put)
			if err == nil {
				err = putErr
				if !attempted {
					err = errors.New("write hook did not attempt PUT")
				}
			}
		}
		if err != nil {
			if errors.Is(putErr, ErrPreconditionFailed) && errors.Is(err, ErrPreconditionFailed) && attempt < maxRetry {
				lastErr = err
				continue
			}
			return nil, fmt.Errorf("put %s: %w", key, err)
		}
		return body, nil
	}
	return nil, fmt.Errorf("merge %s failed after %d retries: %w", key, maxRetry, lastErr)
}

func UpdateOneBook(ctx context.Context, store ObjectStore, key, asin string, update func(book.KindleBook) book.KindleBook) (bool, error) {
	err := mutateBooks(ctx, store, key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		idx := findBookIndex(records, asin)
		if idx == -1 {
			return nil, ErrTargetRemoved
		}
		setBookRecord(&records[idx], update(records[idx].Book))
		return records, nil
	})
	if errors.Is(err, ErrTargetRemoved) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func UpsertBookRecord(ctx context.Context, store ObjectStore, key string, target BookRecord) error {
	return mutateBooks(ctx, store, key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		idx := findBookIndex(records, target.Book.ASIN)
		if idx == -1 {
			return append(records, target), nil
		}
		updated := target.Book
		updated.CreatedAt = records[idx].Book.CreatedAt
		setBookRecord(&records[idx], updated)
		return records, nil
	})
}

func UpsertBookRecordChanged(ctx context.Context, store ObjectStore, key string, target BookRecord) (bool, error) {
	var changed bool
	err := mutateBooks(ctx, store, key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		changed = false
		idx := findBookIndex(records, target.Book.ASIN)
		if idx == -1 {
			changed = true
			return append(records, target), nil
		}
		updated := target.Book
		updated.CreatedAt = records[idx].Book.CreatedAt
		if !bookAmazonFieldsEqual(records[idx].Book, updated) {
			changed = true
		}
		setBookRecord(&records[idx], updated)
		return records, nil
	})
	return changed && err == nil, err
}

func setBookRecord(record *BookRecord, updated book.KindleBook) {
	if !updated.ReleaseDate.IsZero() {
		delete(record.Extra, "ReleaseDate")
	}
	if updated.CurrentPrice.Valid() {
		delete(record.Extra, "CurrentPrice")
	}
	if updated.MaxPrice.Valid() {
		delete(record.Extra, "MaxPrice")
	}
	record.Book = updated
}

func bookAmazonFieldsEqual(a, b book.KindleBook) bool {
	return a.ASIN == b.ASIN &&
		a.Title == b.Title &&
		a.URL == b.URL &&
		a.ReleaseDate.Equal(b.ReleaseDate) &&
		priceEqual(a.CurrentPrice, b.CurrentPrice) &&
		priceEqual(a.MaxPrice, b.MaxPrice)
}

func priceEqual(a, b book.Price) bool {
	return a.Valid() == b.Valid() && a.Yen() == b.Yen()
}

func findBookIndex(records []BookRecord, asin string) int {
	for i, r := range records {
		if r.Book.ASIN == asin {
			return i
		}
	}
	return -1
}

func dedupAndSortBookRecords(records []BookRecord) []BookRecord {
	sorted := dedupBookRecords(records)
	first := make(map[string]book.KindleBook, len(sorted))
	for _, r := range sorted {
		if _, exists := first[r.Book.ASIN]; r.Book.ASIN != "" && !exists {
			first[r.Book.ASIN] = r.Book
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i].Book, sorted[j].Book
		if a.ASIN != "" {
			a = first[a.ASIN]
		}
		if b.ASIN != "" {
			b = first[b.ASIN]
		}
		if !sameBookDay(a.ReleaseDate, b.ReleaseDate) {
			return a.ReleaseDate.After(b.ReleaseDate)
		}
		return a.Title < b.Title
	})
	return sorted
}

func dedupBookRecords(records []BookRecord) []BookRecord {
	groups := make(map[string][]int)
	out := make([]BookRecord, 0, len(records))
	for _, r := range records {
		if r.Book.ASIN == "" {
			out = append(out, r)
			continue
		}
		group := groups[r.Book.ASIN]
		merged := false
		for _, idx := range group {
			if mergeBookRecord(&out[idx], r) {
				merged = true
				break
			}
		}
		if merged {
			continue
		}
		groups[r.Book.ASIN] = append(group, len(out))
		out = append(out, r)
	}
	return out
}

func mergeBookRecord(first *BookRecord, next BookRecord) bool {
	a, b := first.Book, next.Book
	if a.Title != "" && b.Title != "" && a.Title != b.Title ||
		a.URL != "" && b.URL != "" && a.URL != b.URL ||
		!a.ReleaseDate.IsZero() && !b.ReleaseDate.IsZero() && !a.ReleaseDate.Equal(b.ReleaseDate) ||
		!a.CreatedAt.IsZero() && !b.CreatedAt.IsZero() && !a.CreatedAt.Equal(b.CreatedAt) ||
		a.CurrentPrice.Valid() && b.CurrentPrice.Valid() && !priceEqual(a.CurrentPrice, b.CurrentPrice) ||
		a.MaxPrice.Valid() && b.MaxPrice.Valid() && !priceEqual(a.MaxPrice, b.MaxPrice) {
		return false
	}
	for key, value := range next.Extra {
		if original, exists := first.Extra[key]; exists && !sameJSONValue(original, value) || bookFieldHasValue(first.Book, key) {
			return false
		}
	}
	for key := range first.Extra {
		if bookFieldHasValue(next.Book, key) {
			return false
		}
	}
	for key, value := range next.Extra {
		if _, exists := first.Extra[key]; !exists {
			first.Extra = withExtra(first.Extra, key, value)
		}
	}
	if a.Title == "" {
		a.Title = b.Title
	}
	if a.URL == "" {
		a.URL = b.URL
	}
	if a.ReleaseDate.IsZero() {
		a.ReleaseDate = b.ReleaseDate
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = b.CreatedAt
	}
	if !a.CurrentPrice.Valid() {
		a.CurrentPrice = b.CurrentPrice
	}
	if !a.MaxPrice.Valid() {
		a.MaxPrice = b.MaxPrice
	}
	first.Book = a
	return true
}

func bookFieldHasValue(record book.KindleBook, key string) bool {
	switch key {
	case "CurrentPrice":
		return record.CurrentPrice.Valid()
	case "MaxPrice":
		return record.MaxPrice.Valid()
	case "ReleaseDate":
		return !record.ReleaseDate.IsZero()
	case "CreatedAt":
		return !record.CreatedAt.IsZero()
	default:
		return false
	}
}

func sameBookDay(a, b time.Time) bool {
	au := a.UTC()
	bu := b.UTC()
	return au.Year() == bu.Year() && au.Month() == bu.Month() && au.Day() == bu.Day()
}
