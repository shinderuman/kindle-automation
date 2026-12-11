package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

type KnownState struct {
	NotifiedExists    bool
	UpcomingExists    bool
	UnprocessedExists bool
	PaperBookExists   bool
}

type BookFileStore struct {
	store ObjectStore
	key   string
}

var errBookAlreadyExists = errors.New("book already exists")

func (r BookRecord) Matches(other BookRecord) bool {
	return bookAmazonFieldsEqual(r.Book, other.Book) && r.Book.CreatedAt.Equal(other.Book.CreatedAt) &&
		maps.EqualFunc(r.Extra, other.Extra, func(a, b json.RawMessage) bool {
			if bytes.Equal(a, b) {
				return true
			}
			var left, right bytes.Buffer
			return json.Compact(&left, a) == nil && json.Compact(&right, b) == nil && bytes.Equal(left.Bytes(), right.Bytes())
		})
}

func NewBookFileStore(store ObjectStore, key string) *BookFileStore {
	return &BookFileStore{store: store, key: key}
}

func (s *BookFileStore) UpdateOneBook(ctx context.Context, asin string, update func(book.KindleBook) book.KindleBook) (bool, error) {
	return UpdateOneBook(ctx, s.store, s.key, asin, update)
}

func (s *BookFileStore) Upsert(ctx context.Context, b book.KindleBook) error {
	return UpsertBookRecord(ctx, s.store, s.key, BookRecord{Book: b})
}

func (s *BookFileStore) InsertIfMissing(ctx context.Context, b book.KindleBook) (bool, error) {
	return s.InsertIfMissingWithWrite(ctx, b, nil)
}

func (s *BookFileStore) InsertIfMissingWithWrite(ctx context.Context, b book.KindleBook, write func(string, func() error) error) (bool, error) {
	var inserted bool
	err := mutateBooksWithWrite(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		inserted = findBookIndex(records, b.ASIN) == -1
		if inserted {
			return append(records, BookRecord{Book: b}), nil
		}
		return nil, errBookAlreadyExists
	}, write)
	if errors.Is(err, errBookAlreadyExists) {
		return false, nil
	}
	return inserted && err == nil, err
}

func (s *BookFileStore) UpsertChanged(ctx context.Context, b book.KindleBook) (bool, error) {
	return UpsertBookRecordChanged(ctx, s.store, s.key, BookRecord{Book: b})
}

func (s *BookFileStore) Exists(ctx context.Context, asin string) (bool, error) {
	return bookExists(ctx, s.store, s.key, asin)
}

func (s *BookFileStore) ApplyRetentionAndExists(ctx context.Context, asin string, now time.Time) (bool, error) {
	var exists bool
	err := mutateBooks(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		exists = false
		kept := make([]BookRecord, 0, len(records))
		for _, r := range records {
			if r.Book.ASIN == asin {
				exists = true
			}
			if r.Book.ReleaseDate.After(now) {
				kept = append(kept, r)
			}
		}
		return kept, nil
	})
	return exists, err
}

func (s *BookFileStore) Delete(ctx context.Context, asin string) error {
	return mutateBooks(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		kept := make([]BookRecord, 0, len(records))
		for _, r := range records {
			if r.Book.ASIN != asin {
				kept = append(kept, r)
			}
		}
		return kept, nil
	})
}

func (s *BookFileStore) DeleteIfUnchanged(ctx context.Context, checked BookRecord) error {
	return s.DeleteIfUnchangedWithWrite(ctx, checked, nil)
}

func (s *BookFileStore) DeleteIfUnchangedWithWrite(ctx context.Context, checked BookRecord, write func(string, func() error) error) error {
	err := mutateBooksWithWrite(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		idx := findBookIndex(records, checked.Book.ASIN)
		if idx == -1 {
			return nil, ErrTargetRemoved
		}
		if !records[idx].Matches(checked) {
			return nil, fmt.Errorf("paper book changed since edition was checked: %s: %w", checked.Book.ASIN, ErrTargetChanged)
		}
		return append(records[:idx], records[idx+1:]...), nil
	}, write)
	if errors.Is(err, ErrTargetRemoved) {
		return nil
	}
	return err
}

func (s *BookFileStore) Books(ctx context.Context) ([]book.KindleBook, error) {
	obj, err := s.store.Get(ctx, s.key)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", s.key, err)
	}
	records, err := DecodeBooks(obj.Body)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.key, err)
	}
	books := make([]book.KindleBook, len(records))
	for i, r := range records {
		books[i] = r.Book
	}
	return books, nil
}

func (s *BookFileStore) Book(ctx context.Context, asin string) (book.KindleBook, bool, error) {
	record, exists, err := s.Record(ctx, asin)
	return record.Book, exists, err
}

func (s *BookFileStore) Record(ctx context.Context, asin string) (BookRecord, bool, error) {
	record, exists, _, err := s.VersionedRecord(ctx, asin)
	return record, exists, err
}

func (s *BookFileStore) VersionedRecord(ctx context.Context, asin string) (BookRecord, bool, string, error) {
	obj, err := s.store.Get(ctx, s.key)
	if err != nil {
		return BookRecord{}, false, "", fmt.Errorf("get %s: %w", s.key, err)
	}
	records, err := DecodeBooks(obj.Body)
	if err != nil {
		return BookRecord{}, false, "", fmt.Errorf("decode %s: %w", s.key, err)
	}
	idx := findBookIndex(records, asin)
	if idx == -1 {
		return BookRecord{}, false, obj.revision(), nil
	}
	return records[idx], true, obj.revision(), nil
}

type AuthorFileStore struct {
	store ObjectStore
	key   string
}

func NewAuthorFileStore(store ObjectStore, key string) *AuthorFileStore {
	return &AuthorFileStore{store: store, key: key}
}

func (s *AuthorFileStore) Authors(ctx context.Context) ([]book.Author, error) {
	obj, err := s.store.Get(ctx, s.key)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", s.key, err)
	}
	records, err := DecodeAuthors(obj.Body)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.key, err)
	}
	authors := make([]book.Author, len(records))
	for i, r := range records {
		authors[i] = r.Author
	}
	return authors, nil
}

func (s *AuthorFileStore) UpdateLatestRelease(ctx context.Context, authorName string, releaseDate time.Time, title, url string) (bool, error) {
	changed, _, err := s.ApplyLatestRelease(ctx, authorName, releaseDate, title, url)
	return changed, err
}

func (s *AuthorFileStore) ApplyLatestRelease(ctx context.Context, authorName string, releaseDate time.Time, title, url string) (bool, bool, error) {
	var changed bool
	var exists bool
	err := mutateAuthors(ctx, s.store, s.key, defaultMergeRetries, func(records []AuthorRecord) ([]AuthorRecord, error) {
		changed, exists = false, false
		for i, r := range records {
			if r.Author.Name != authorName {
				continue
			}
			exists = true
			if releaseDate.After(r.Author.LatestReleaseDate) {
				records[i].Author.LatestReleaseDate = releaseDate
				records[i].Author.LatestReleaseTitle = title
				records[i].Author.LatestReleaseURL = url
				delete(records[i].Extra, "LatestReleaseDate")
				changed = true
			}
		}
		return sortAuthorRecords(records), nil
	})
	return changed, exists, err
}

type KnownStateQuerier struct {
	store          ObjectStore
	notifiedKey    string
	upcomingKey    string
	unprocessedKey string
	paperBooksKey  string
}

func NewKnownStateQuerier(store ObjectStore, notifiedKey, upcomingKey, unprocessedKey, paperBooksKey string) *KnownStateQuerier {
	return &KnownStateQuerier{store: store, notifiedKey: notifiedKey, upcomingKey: upcomingKey, unprocessedKey: unprocessedKey, paperBooksKey: paperBooksKey}
}

func (q *KnownStateQuerier) KnownState(ctx context.Context, kindleASIN, paperASIN string) (KnownState, error) {
	state := KnownState{}
	state.NotifiedExists = false
	if exists, err := bookExists(ctx, q.store, q.notifiedKey, kindleASIN); err != nil {
		return state, err
	} else {
		state.NotifiedExists = exists
	}
	if exists, err := bookExists(ctx, q.store, q.upcomingKey, kindleASIN); err != nil {
		return state, err
	} else {
		state.UpcomingExists = exists
	}
	if exists, err := bookExists(ctx, q.store, q.unprocessedKey, kindleASIN); err != nil {
		return state, err
	} else {
		state.UnprocessedExists = exists
	}
	if exists, err := bookExists(ctx, q.store, q.paperBooksKey, paperASIN); err != nil {
		return state, err
	} else {
		state.PaperBookExists = exists
	}
	return state, nil
}

func mutateAuthors(ctx context.Context, store ObjectStore, key string, maxRetry int, mutate func([]AuthorRecord) ([]AuthorRecord, error)) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetry; attempt++ {
		obj, err := store.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("get %s: %w", key, err)
		}
		records, err := DecodeAuthors(obj.Body)
		if err != nil {
			return fmt.Errorf("decode %s: %w", key, err)
		}
		next, err := mutate(records)
		if err != nil {
			return err
		}
		body, err := EncodeAuthors(next)
		if err != nil {
			return fmt.Errorf("encode %s: %w", key, err)
		}
		if bytes.Equal(body, obj.Body) {
			return nil
		}
		if err := store.Put(ctx, key, body, PutOptions{IfMatch: obj.ETag}); err != nil {
			if errors.Is(err, ErrPreconditionFailed) && attempt < maxRetry {
				lastErr = err
				continue
			}
			return fmt.Errorf("put %s: %w", key, err)
		}
		return nil
	}
	return fmt.Errorf("merge %s failed after %d retries: %w", key, maxRetry, lastErr)
}

func bookExists(ctx context.Context, store ObjectStore, key, asin string) (bool, error) {
	obj, err := store.Get(ctx, key)
	if err != nil {
		return false, fmt.Errorf("get %s: %w", key, err)
	}
	records, err := DecodeBooks(obj.Body)
	if err != nil {
		return false, fmt.Errorf("decode %s: %w", key, err)
	}
	return findBookIndex(records, asin) != -1, nil
}

func sortAuthorRecords(records []AuthorRecord) []AuthorRecord {
	byName := make(map[string]AuthorRecord, len(records))
	authors := make([]book.Author, 0, len(records))
	for _, r := range records {
		if _, exists := byName[r.Author.Name]; !exists {
			byName[r.Author.Name] = r
			authors = append(authors, r.Author)
		}
	}
	sorted := book.SortAuthors(book.DedupAuthors(authors))
	out := make([]AuthorRecord, 0, len(sorted))
	for _, a := range sorted {
		r := byName[a.Name]
		r.Author = a
		out = append(out, r)
	}
	return out
}
