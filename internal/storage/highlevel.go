package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	}, nil)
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
			if r.Book.ReleaseDate.IsZero() || r.Book.ReleaseDate.After(now) {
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
		if err := checkBookRecords(records, checked); err != nil {
			return nil, err
		}
		kept := make([]BookRecord, 0, len(records))
		for _, record := range records {
			if record.Book.ASIN != checked.Book.ASIN {
				kept = append(kept, record)
			}
		}
		return kept, nil
	}, write)
	if errors.Is(err, ErrTargetRemoved) {
		return nil
	}
	return err
}

func checkBookRecords(records []BookRecord, checked BookRecord) error {
	var found bool
	for _, record := range records {
		if record.Book.ASIN != checked.Book.ASIN {
			continue
		}
		found = true
		if !record.Matches(checked) {
			return fmt.Errorf("book %s: %w", checked.Book.ASIN, ErrTargetChanged)
		}
	}
	if !found {
		return ErrTargetRemoved
	}
	return nil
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

type AuthorRelease struct {
	Date       time.Time
	Title, URL string
}

type AuthorReleaseWrite struct {
	Before, After string
	OriginalRows  []authorReleaseOrigin `json:",omitempty"`
}

type authorReleaseOrigin struct {
	Record AuthorRecord
	Owned  bool
}

type authorReleaseRow struct {
	record  AuthorRecord
	before  string
	origins []authorReleaseOrigin
	noMerge bool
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
	return s.ApplyLatestReleaseWithHistory(ctx, authorName, AuthorRelease{Date: releaseDate, Title: title, URL: url}, nil, nil, nil)
}

func (s *AuthorFileStore) ApplyLatestReleaseWithHistory(ctx context.Context, authorName string, release AuthorRelease,
	history []AuthorReleaseWrite, baseline *AuthorRelease, recordWrites func([]AuthorReleaseWrite) (func(error) error, error)) (bool, bool, error) {
	var changed bool
	var exists bool
	var writes []AuthorReleaseWrite
	err := mutateAuthors(ctx, s.store, s.key, defaultMergeRetries, func(records []AuthorRecord) ([]AuthorRecord, error) {
		changed, exists = false, false
		writes = nil
		rows := make([]authorReleaseRow, 0, len(records))
		claimed := make(map[string]bool)
		for _, r := range records {
			if r.Author.Name != authorName {
				rows = append(rows, authorReleaseRow{record: r})
				continue
			}
			exists = true
			next, updated, err := planAuthorRelease(r, release, history, baseline, recordWrites != nil, claimed)
			if err != nil {
				return nil, err
			}
			changed = changed || updated
			rows = append(rows, next...)
		}
		updated := make([]AuthorRecord, len(rows))
		for i, row := range rows {
			updated[i] = row.record
		}
		groups := groupAuthorRecords(updated, func(index int) bool {
			return rows[index].noMerge || updated[index].Author.Name != authorName
		})
		for _, group := range groups {
			if recordWrites == nil {
				break
			}
			origins, before := authorReleaseGroupHistory(group, rows)
			if len(before) == 0 {
				continue
			}
			after, err := authorRecordDigest(group.record)
			if err != nil {
				return nil, err
			}
			for _, digest := range before {
				if digest != after || len(group.sources) > 1 {
					writes = append(writes, AuthorReleaseWrite{Before: digest, After: after, OriginalRows: origins})
				}
			}
		}
		return authorGroupRecords(groups), nil
	}, func() (func(error) error, error) {
		if recordWrites != nil && len(writes) > 0 {
			return recordWrites(writes)
		}
		return nil, nil
	})
	return changed, exists, err
}

func planAuthorRelease(record AuthorRecord, release AuthorRelease, history []AuthorReleaseWrite, baseline *AuthorRelease,
	track bool, claimed map[string]bool) ([]authorReleaseRow, bool, error) {
	row := authorReleaseRow{record: record, origins: []authorReleaseOrigin{{Record: record}}}
	update := release.Date.After(record.Author.LatestReleaseDate)
	if track {
		digest, err := authorRecordDigest(record)
		if err != nil {
			return nil, false, err
		}
		if previous, found := matchingAuthorWrite(history, digest); found {
			if claimed[digest] {
				return []authorReleaseRow{row}, false, nil
			}
			claimed[digest] = true
			row.before = digest
			row.origins = previous.OriginalRows
			row.noMerge = len(previous.OriginalRows) == 0
			if release.matches(record.Author) {
				return []authorReleaseRow{row}, false, nil
			}
			if row.noMerge {
				row.record = authorWithRelease(record, release)
				return []authorReleaseRow{row}, true, nil
			}
			rows := make([]authorReleaseRow, 0, len(previous.OriginalRows))
			for _, origin := range previous.OriginalRows {
				next := authorReleaseRow{record: origin.Record, origins: []authorReleaseOrigin{origin}}
				if origin.Owned && (sameAuthorReleaseBook(origin.Record.Author.LatestReleaseURL, release.URL) ||
					release.Date.After(origin.Record.Author.LatestReleaseDate)) {
					next.record = authorWithRelease(origin.Record, release)
					next.before = digest
				} else {
					next.origins[0].Owned = false
				}
				rows = append(rows, next)
			}
			return rows, true, nil
		}
		if len(history) > 0 {
			update = update && slices.ContainsFunc(history, func(write AuthorReleaseWrite) bool { return write.Before == digest })
		} else if baseline != nil {
			update = baseline.matches(record.Author) && !release.matches(record.Author)
		}
		if update {
			row.before = digest
			row.origins[0].Owned = true
		}
	}
	if update {
		row.record = authorWithRelease(record, release)
	}
	return []authorReleaseRow{row}, update, nil
}

func (release AuthorRelease) matches(author book.Author) bool {
	return release.Date.Equal(author.LatestReleaseDate) && release.Title == author.LatestReleaseTitle &&
		release.URL == author.LatestReleaseURL
}

func sameAuthorReleaseBook(first, second string) bool {
	if first != "" && book.CleanURL(first) == book.CleanURL(second) {
		return true
	}
	asin := book.AmazonBookASIN(first)
	return asin != "" && asin == book.AmazonBookASIN(second)
}

func (write AuthorReleaseWrite) Equal(other AuthorReleaseWrite) bool {
	return write.Before == other.Before && write.After == other.After &&
		slices.EqualFunc(write.OriginalRows, other.OriginalRows, func(a, b authorReleaseOrigin) bool {
			left, right := a.Record.Author, b.Record.Author
			return a.Owned == b.Owned && left.Name == right.Name && left.URL == right.URL &&
				left.LatestReleaseTitle == right.LatestReleaseTitle && left.LatestReleaseURL == right.LatestReleaseURL &&
				left.LatestReleaseDate.Equal(right.LatestReleaseDate) && maps.EqualFunc(a.Record.Extra, b.Record.Extra, sameJSONValue)
		})
}

func authorWithRelease(record AuthorRecord, release AuthorRelease) AuthorRecord {
	record.Author.LatestReleaseDate = release.Date
	record.Author.LatestReleaseTitle = release.Title
	record.Author.LatestReleaseURL = release.URL
	if record.Extra["LatestReleaseDate"] != nil {
		record.Extra = maps.Clone(record.Extra)
		delete(record.Extra, "LatestReleaseDate")
	}
	return record
}

func authorReleaseGroupHistory(group authorRecordGroup, rows []authorReleaseRow) ([]authorReleaseOrigin, []string) {
	var origins []authorReleaseOrigin
	var before []string
	canRestore := true
	for _, index := range group.sources {
		row := rows[index]
		if row.before != "" && !slices.Contains(before, row.before) {
			before = append(before, row.before)
		}
		if len(row.origins) == 0 {
			canRestore = false
		} else {
			origins = append(origins, row.origins...)
		}
	}
	if !canRestore {
		origins = nil
	}
	return origins, before
}

func matchingAuthorWrite(history []AuthorReleaseWrite, digest string) (AuthorReleaseWrite, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].After == digest {
			return history[i], true
		}
	}
	return AuthorReleaseWrite{}, false
}

func (s *AuthorFileStore) RestoreLatestRelease(ctx context.Context, author string, history []AuthorReleaseWrite) error {
	return mutateAuthors(ctx, s.store, s.key, defaultMergeRetries, func(records []AuthorRecord) ([]AuthorRecord, error) {
		restored := false
		next := make([]AuthorRecord, 0, len(records))
		claimed := make(map[string]bool)
		for _, record := range records {
			if record.Author.Name != author {
				next = append(next, record)
				continue
			}
			digest, err := authorRecordDigest(record)
			if err != nil {
				return nil, err
			}
			if claimed[digest] {
				next = append(next, record)
				continue
			}
			rows, changed, err := restoreAuthorRecord(record, digest, history, make(map[string]bool))
			if err != nil {
				return nil, err
			}
			if changed {
				claimed[digest] = true
			}
			next = append(next, rows...)
			restored = restored || changed
		}
		if !restored {
			return nil, nil
		}
		sort.SliceStable(next, func(i, j int) bool { return book.AuthorBefore(next[i].Author, next[j].Author) })
		return next, nil
	}, nil)
}

func restoreAuthorRecord(record AuthorRecord, digest string, history []AuthorReleaseWrite, visited map[string]bool) ([]AuthorRecord, bool, error) {
	previous, found := matchingAuthorWrite(history, digest)
	if !found || len(previous.OriginalRows) == 0 || visited[digest] {
		return []AuthorRecord{record}, false, nil
	}
	visited[digest] = true
	defer delete(visited, digest)
	var rows []AuthorRecord
	for _, origin := range previous.OriginalRows {
		if !origin.Owned {
			rows = append(rows, origin.Record)
			continue
		}
		originDigest, err := authorRecordDigest(origin.Record)
		if err != nil {
			return nil, false, err
		}
		restored, _, err := restoreAuthorRecord(origin.Record, originDigest, history, visited)
		if err != nil {
			return nil, false, err
		}
		rows = append(rows, restored...)
	}
	return rows, true, nil
}

func authorRecordDigest(record AuthorRecord) (string, error) {
	body, err := EncodeAuthors([]AuthorRecord{record})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(body)), nil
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

func mutateAuthors(ctx context.Context, store ObjectStore, key string, maxRetry int, mutate func([]AuthorRecord) ([]AuthorRecord, error),
	beforeWrite func() (func(error) error, error)) error {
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
		if next == nil {
			return nil
		}
		body, err := EncodeAuthors(next)
		if err != nil {
			return fmt.Errorf("encode %s: %w", key, err)
		}
		if bytes.Equal(body, obj.Body) {
			return nil
		}
		var finishWrite func(error) error
		if beforeWrite != nil {
			finishWrite, err = beforeWrite()
			if err != nil {
				return err
			}
		}
		putErr := store.Put(ctx, key, body, PutOptions{IfMatch: obj.ETag})
		if finishWrite != nil {
			if receiptErr := finishWrite(putErr); receiptErr != nil {
				return errors.Join(putErr, receiptErr)
			}
		}
		if putErr != nil {
			if errors.Is(putErr, ErrPreconditionFailed) && attempt < maxRetry {
				lastErr = putErr
				continue
			}
			return fmt.Errorf("put %s: %w", key, putErr)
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

type authorRecordGroup struct {
	record  AuthorRecord
	sources []int
}

func groupAuthorRecords(records []AuthorRecord, noMerge func(int) bool) []authorRecordGroup {
	byName := make(map[string][]int, len(records))
	out := make([]authorRecordGroup, 0, len(records))
	for index, r := range records {
		if r.Author.Name != "" && (noMerge == nil || !noMerge(index)) {
			group := byName[r.Author.Name]
			merged := false
			for _, i := range group {
				if mergeAuthorRecord(&out[i].record, r) {
					out[i].sources = append(out[i].sources, index)
					merged = true
					break
				}
			}
			if merged {
				continue
			}
			byName[r.Author.Name] = append(group, len(out))
		}
		out = append(out, authorRecordGroup{record: r, sources: []int{index}})
	}
	sort.SliceStable(out, func(i, j int) bool { return book.AuthorBefore(out[i].record.Author, out[j].record.Author) })
	return out
}

func authorGroupRecords(groups []authorRecordGroup) []AuthorRecord {
	records := make([]AuthorRecord, len(groups))
	for i, group := range groups {
		records[i] = group.record
	}
	return records
}

func mergeAuthorRecord(first *AuthorRecord, next AuthorRecord) bool {
	a, b := first.Author, next.Author
	if a.URL != b.URL || a.LatestReleaseTitle != b.LatestReleaseTitle || a.LatestReleaseURL != b.LatestReleaseURL ||
		!a.LatestReleaseDate.Equal(b.LatestReleaseDate) {
		return false
	}
	for key, value := range next.Extra {
		if existing, present := first.Extra[key]; present && !sameJSONValue(existing, value) {
			return false
		}
	}
	extra := maps.Clone(first.Extra)
	for key, value := range next.Extra {
		if _, present := extra[key]; !present {
			extra = withExtra(extra, key, value)
		}
	}
	first.Extra = extra
	return true
}
