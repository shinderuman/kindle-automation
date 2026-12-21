package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

type KnownState struct {
	NotifiedExists  bool
	Upcoming        *book.KindleBook
	Unprocessed     *book.KindleBook
	PaperBookExists bool
}

type BookFileStore struct {
	store ObjectStore
	key   string
}

var errBookAlreadyExists = errors.New("book already exists")

func (r BookRecord) Matches(other BookRecord) bool {
	return bookAmazonFieldsEqual(r.Book, other.Book) && r.Book.CreatedAt.Equal(other.Book.CreatedAt) &&
		maps.EqualFunc(r.Extra, other.Extra, sameJSONValue)
}

func sameJSONValue(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var left, right bytes.Buffer
	return json.Compact(&left, a) == nil && json.Compact(&right, b) == nil && bytes.Equal(left.Bytes(), right.Bytes())
}

func NewBookFileStore(store ObjectStore, key string) *BookFileStore {
	return &BookFileStore{store: store, key: key}
}

func (s *BookFileStore) UpdateOneBook(ctx context.Context, asin string, update func(book.KindleBook) book.KindleBook) (bool, error) {
	return UpdateOneBook(ctx, s.store, s.key, asin, update)
}

func (s *BookFileStore) FillMissingPrice(ctx context.Context, checked []BookRecord, price book.Price) ([]BookRecord, error) {
	if len(checked) == 0 {
		return nil, ErrTargetRemoved
	}
	updated := checked[0]
	asin := updated.Book.ASIN
	if updated.Book.CurrentPrice.Valid() || updated.Extra["CurrentPrice"] != nil {
		return checked, nil
	}
	updated.Book.CurrentPrice = price
	if !updated.Book.MaxPrice.Valid() && updated.Extra["MaxPrice"] == nil {
		updated.Book.MaxPrice = price
	}
	body, err := mutateBooksReturningBody(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		index := findBookIndex(records, asin)
		if index == -1 {
			return nil, ErrTargetRemoved
		}
		if !slices.EqualFunc(bookRecordsForASIN(records, asin), checked, BookRecord.Matches) {
			return nil, fmt.Errorf("book %s: %w", asin, ErrTargetChanged)
		}
		records[index].Book = updated.Book
		return records, nil
	})
	if err != nil {
		return nil, err
	}
	saved, err := DecodeBooks(body)
	if err != nil {
		return nil, err
	}
	return bookRecordsForASIN(saved, asin), nil
}

func (s *BookFileStore) RecordsForASIN(ctx context.Context, asin string) ([]BookRecord, error) {
	records, err := s.Records(ctx)
	if err != nil {
		return nil, err
	}
	return bookRecordsForASIN(records, asin), nil
}

func bookRecordsForASIN(records []BookRecord, asin string) []BookRecord {
	var matching []BookRecord
	for _, record := range records {
		if record.Book.ASIN == asin {
			matching = append(matching, record)
		}
	}
	return matching
}

func (s *BookFileStore) Upsert(ctx context.Context, b book.KindleBook) error {
	return UpsertBookRecord(ctx, s.store, s.key, BookRecord{Book: b})
}

func (s *BookFileStore) InsertIfMissing(ctx context.Context, b book.KindleBook) (bool, error) {
	var inserted bool
	err := mutateBooks(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		inserted = findBookIndex(records, b.ASIN) == -1
		if inserted {
			return append(records, BookRecord{Book: b}), nil
		}
		return nil, errBookAlreadyExists
	})
	if errors.Is(err, errBookAlreadyExists) {
		return false, nil
	}
	return inserted && err == nil, err
}

func (s *BookFileStore) UpsertChanged(ctx context.Context, b book.KindleBook) (bool, error) {
	return UpsertBookRecordChanged(ctx, s.store, s.key, BookRecord{Book: b})
}

func (s *BookFileStore) Exists(ctx context.Context, asin string) (bool, error) {
	_, exists, err := s.Record(ctx, asin)
	return exists, err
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
			if r.Book.ReleaseDate.IsZero() || r.Book.ReleaseDate.After(now) {
				kept = append(kept, r)
			}
		}
		return kept, nil
	})
	return exists, err
}

func (s *BookFileStore) DeleteChecked(ctx context.Context, checked []BookRecord) error {
	if len(checked) == 0 {
		return nil
	}
	asin := checked[0].Book.ASIN
	return mutateBooks(ctx, s.store, s.key, defaultMergeRetries, func(records []BookRecord) ([]BookRecord, error) {
		current := bookRecordsForASIN(records, asin)
		if len(current) == 0 {
			return records, nil
		}
		if !slices.EqualFunc(current, checked, BookRecord.Matches) {
			return nil, ErrTargetChanged
		}
		return slices.DeleteFunc(records, func(record BookRecord) bool {
			return record.Book.ASIN == asin
		}), nil
	})
}

func (s *BookFileStore) Books(ctx context.Context) ([]book.KindleBook, error) {
	records, err := s.Records(ctx)
	if err != nil {
		return nil, err
	}
	books := make([]book.KindleBook, len(records))
	for i, r := range records {
		books[i] = r.Book
	}
	return books, nil
}

func (s *BookFileStore) Records(ctx context.Context) ([]BookRecord, error) {
	obj, err := s.store.Get(ctx, s.key)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", s.key, err)
	}
	records, err := DecodeBooks(obj.Body)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.key, err)
	}
	return records, nil
}

func (s *BookFileStore) Book(ctx context.Context, asin string) (book.KindleBook, bool, error) {
	record, exists, err := s.Record(ctx, asin)
	return record.Book, exists, err
}

func (s *BookFileStore) Record(ctx context.Context, asin string) (BookRecord, bool, error) {
	records, err := s.Records(ctx)
	if err != nil {
		return BookRecord{}, false, err
	}
	idx := findBookIndex(records, asin)
	if idx == -1 {
		return BookRecord{}, false, nil
	}
	return records[idx], true, nil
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
	jst := time.FixedZone("JST", 9*60*60)
	var original book.Author
	var originalDate json.RawMessage
	for attempt := 0; ; attempt++ {
		obj, err := s.store.Get(ctx, s.key)
		if err != nil {
			return false, false, fmt.Errorf("get %s: %w", s.key, err)
		}
		records, err := DecodeAuthors(obj.Body)
		if err != nil {
			return false, false, fmt.Errorf("decode %s: %w", s.key, err)
		}
		index := slices.IndexFunc(records, func(row AuthorRecord) bool { return row.Author.Name == authorName })
		if index < 0 {
			return false, false, nil
		}
		row := &records[index]
		if attempt == 0 {
			original = row.Author
			originalDate = row.Extra["LatestReleaseDate"]
		} else if !row.Author.LatestReleaseDate.Equal(original.LatestReleaseDate) ||
			!bytes.Equal(row.Extra["LatestReleaseDate"], originalDate) ||
			row.Author.LatestReleaseTitle != original.LatestReleaseTitle || row.Author.LatestReleaseURL != original.LatestReleaseURL ||
			row.Author.URL != original.URL {
			return false, true, nil
		}
		changed := releaseDate.In(jst).Format(time.DateOnly) > row.Author.LatestReleaseDate.In(jst).Format(time.DateOnly)
		if changed {
			row.Author.LatestReleaseDate = releaseDate
			row.Author.LatestReleaseTitle = title
			row.Author.LatestReleaseURL = url
			delete(row.Extra, "LatestReleaseDate")
		}
		sort.SliceStable(records, func(i, j int) bool {
			return book.AuthorBefore(records[i].Author, records[j].Author)
		})
		body, err := EncodeAuthors(records)
		if err != nil {
			return false, true, err
		}
		if bytes.Equal(body, obj.Body) {
			return false, true, nil
		}
		err = s.store.Put(ctx, s.key, body, PutOptions{IfMatch: obj.ETag})
		if errors.Is(err, ErrPreconditionFailed) && attempt < defaultMergeRetries {
			continue
		}
		if err != nil {
			return false, true, fmt.Errorf("put %s: %w", s.key, err)
		}
		return changed, true, nil
	}
}

type KnownStateQuerier struct {
	store          ObjectStore
	notifiedKey    string
	upcoming       *BookFileStore
	unprocessedKey string
	paperBooksKey  string
}

func NewKnownStateQuerier(store ObjectStore, notifiedKey string, upcoming *BookFileStore, unprocessedKey, paperBooksKey string) *KnownStateQuerier {
	return &KnownStateQuerier{store: store, notifiedKey: notifiedKey, upcoming: upcoming, unprocessedKey: unprocessedKey, paperBooksKey: paperBooksKey}
}

func (q *KnownStateQuerier) KnownState(ctx context.Context, kindleASIN, paperASIN string) (KnownState, error) {
	state := KnownState{}
	var err error
	state.NotifiedExists, err = bookExists(ctx, q.store, q.notifiedKey, kindleASIN)
	if err != nil {
		return state, err
	}
	state.PaperBookExists, err = bookExists(ctx, q.store, q.paperBooksKey, paperASIN)
	if err != nil {
		return state, err
	}
	tracked, exists, err := NewBookFileStore(q.store, q.unprocessedKey).Book(ctx, kindleASIN)
	if err != nil {
		return state, err
	}
	if exists {
		state.Unprocessed = &tracked
	}
	upcoming, exists, err := q.upcoming.Book(ctx, kindleASIN)
	if err != nil {
		return state, err
	}
	if exists {
		state.Upcoming = &upcoming
	}
	return state, nil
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
