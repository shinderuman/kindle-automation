package storage

import (
	"bytes"
	"context"
	"crypto/rand"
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
	NotifiedExists  bool
	Upcoming        *book.KindleBook
	Unprocessed     *book.KindleBook
	PaperBookExists bool
}

type BookFileStore struct {
	Observe func([]BookRecord) error
	store   ObjectStore
	key     string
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
		if s.Observe != nil {
			if err := s.Observe(records); err != nil {
				return nil, err
			}
		}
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
	records, _, err := s.readRecords(ctx)
	return records, err
}

func (s *BookFileStore) readRecords(ctx context.Context) ([]BookRecord, string, error) {
	obj, err := s.store.Get(ctx, s.key)
	if err != nil {
		return nil, "", fmt.Errorf("get %s: %w", s.key, err)
	}
	records, err := DecodeBooks(obj.Body)
	if err != nil {
		return nil, "", fmt.Errorf("decode %s: %w", s.key, err)
	}
	if s.Observe != nil {
		if err := s.Observe(records); err != nil {
			return nil, "", err
		}
	}
	return records, obj.revision(), nil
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
	records, revision, err := s.readRecords(ctx)
	if err != nil {
		return BookRecord{}, false, "", err
	}
	idx := findBookIndex(records, asin)
	if idx == -1 {
		return BookRecord{}, false, revision, nil
	}
	return records[idx], true, revision, nil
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
	Returned      []string `json:",omitempty"`
	Before, After string
	OriginalRows  []authorReleaseOrigin `json:",omitempty"`
	Separate      bool                  `json:",omitempty"`
	Superseded    bool                  `json:",omitempty"`
}

type authorReleaseOrigin struct {
	Record      AuthorRecord
	Owned       bool
	Predecessor *authorReleasePredecessor `json:",omitempty"`
}

type authorReleasePredecessor struct {
	Digest string
	Origin authorReleaseOrigin
}

type AuthorReleaseAlias struct {
	Predecessor string
	Write       AuthorReleaseWrite
}

type AuthorReleaseAliases []AuthorReleaseAlias

func (a AuthorReleaseAliases) forHistory(history map[string]AuthorReleaseWrite) []AuthorReleaseAlias {
	var aliases []AuthorReleaseAlias
	for _, alias := range a {
		if _, found := history[alias.Predecessor]; found {
			aliases = append(aliases, alias)
		}
	}
	return aliases
}

type authorReleaseRow struct {
	returned bool
	record   AuthorRecord
	before   string
	origins  []authorReleaseOrigin
	noMerge  bool
	separate bool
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
	return s.ApplyAuthorRelease(ctx, authorName, AuthorRelease{Date: releaseDate, Title: title, URL: url}, AuthorReleaseUpdate{})
}

type SeenAuthorRelease struct {
	Version AuthorRelease `json:",omitzero"`
	Before  []string      `json:",omitempty"`
	Matched []string      `json:",omitempty"`
}

type AuthorReleaseUpdate struct {
	Reconcile    func(AuthorRestoreSnapshot) (map[string]string, AuthorReleaseAliases, error)
	ObserveOnly  bool
	Seen         *SeenAuthorRelease
	Matched      *[]string
	Preserved    *[]string
	SearchCard   bool
	History      []AuthorReleaseWrite
	OtherWorks   [][]AuthorReleaseWrite
	Baseline     *AuthorRelease
	BaselineRows map[string]int
	Observed     map[string]int
	Consumed     map[string]string
	Aliases      AuthorReleaseAliases
	Rejected     []AuthorReleaseWrite
	RecordWrites func([]AuthorReleaseWrite) (func(error) error, error)
}

func (update AuthorReleaseUpdate) baselineAfterRestores(original map[string]int) (map[string]int, error) {
	if len(original) == 0 || len(update.History) != 0 || len(update.Rejected) == 0 {
		return original, nil
	}
	restored := authorWritesByDigest(update.Rejected)
	for digest := range restored {
		if revision, ok := update.Consumed[digest]; !ok || revision != "" {
			delete(restored, digest)
		}
	}
	baseline := maps.Clone(original)
	for digest := range original {
		prior, ok := restored[digest]
		if !ok {
			continue
		}
		origins, err := removeRejectedAuthorOrigins(prior.OriginalRows, restored, map[string]bool{digest: true})
		if err != nil {
			return nil, err
		}
		delete(baseline, digest)
		for _, origin := range origins {
			if !origin.Owned {
				continue
			}
			id, err := authorRecordDigest(origin.Record)
			if err != nil {
				return nil, err
			}
			baseline[id]++
		}
	}
	return baseline, nil
}

func (s *AuthorFileStore) ApplyAuthorRelease(ctx context.Context, authorName string, release AuthorRelease,
	update AuthorReleaseUpdate) (bool, bool, error) {
	if len(update.Rejected) > 0 {
		rejected := authorWritesByDigest(update.Rejected)
		update.History = slices.Clone(update.History)
		for i, write := range update.History {
			origins, err := removeRejectedAuthorOrigins(write.OriginalRows, rejected, make(map[string]bool))
			if err != nil {
				return false, false, err
			}
			update.History[i].OriginalRows = origins
			if !write.Separate {
				rejected[write.After] = update.History[i]
			}
		}
	}
	otherHistory := slices.Concat(update.OtherWorks...)
	confirmed := make(map[string]int)
	var protectedRows []string
	var rename bool
	if seen := update.Seen; seen != nil && seen.Version.Date.Equal(release.Date) {
		for _, id := range seen.Matched {
			confirmed[id]++
		}
		protectedRows = seen.Before
		rename = seen.Version.Title != release.Title
	}
	history := indexAuthorWrites(append(update.OtherWorks, update.History))
	var changed bool
	var exists bool
	var writes []AuthorReleaseWrite
	var initialRows, observed map[string]int
	original := update
	err := mutateAuthors(ctx, s.store, s.key, defaultMergeRetries, func(records []AuthorRecord, obj Object) ([]AuthorRecord, error) {
		update := original
		if update.Reconcile != nil {
			var err error
			update.Consumed, update.Aliases, err = update.Reconcile(authorRestoreSnapshot(obj))
			if err != nil {
				return nil, err
			}
		}
		if update.ObserveOnly {
			counts, err := authorRowCounts(records, authorName)
			if update.Observed != nil {
				maps.Copy(update.Observed, counts)
			}
			exists = len(counts) > 0
			return nil, err
		}
		baseline, err := update.baselineAfterRestores(original.BaselineRows)
		if err != nil {
			return nil, err
		}
		update.BaselineRows = baseline
		allowed, err := update.baselineAfterRestores(initialRows)
		if err != nil {
			return nil, err
		}
		aliases, err := update.Aliases.writesForUpdate(update.History, update.Rejected)
		if err != nil {
			return nil, err
		}
		otherAliases, err := update.Aliases.writesForUpdate(otherHistory, update.Rejected)
		if err != nil {
			return nil, err
		}
		otherWorks := authorWritesByDigest(otherHistory)
		protected, err := history.coveredRows(records, authorName)
		if err != nil {
			return nil, err
		}
		maps.Copy(protected, history.unrestoredAncestors(update.Consumed, update.Aliases))
		covered := maps.Clone(protected)
		for _, alias := range update.Aliases {
			protected[alias.Write.After] = true
		}
		for digest := range aliases {
			protected[digest] = true
		}
		for digest := range otherAliases {
			protected[digest] = true
		}
		if update.Preserved != nil {
			*update.Preserved = nil
		}
		changed, exists = false, false
		writes = nil
		rows := make([]authorReleaseRow, 0, len(records))
		claimed := make(map[string]bool)
		observed = make(map[string]int)
		remaining := maps.Clone(allowed)
		for _, r := range records {
			if r.Author.Name != authorName {
				rows = append(rows, authorReleaseRow{record: r})
				continue
			}
			exists = true
			var digest string
			if update.RecordWrites != nil || len(protected) > 0 {
				var err error
				digest, err = authorRecordDigest(r)
				if err != nil {
					return nil, err
				}
				observed[digest]++
				if limit := confirmed[digest]; limit > 0 && observed[digest] > limit {
					rows = append(rows, authorReleaseRow{record: r, noMerge: true})
					continue
				}
				_, written := otherWorks[digest]
				preserve := rename && !written && len(otherAliases[digest]) == 0 && !history.returned[digest] &&
					!sameAuthorReleaseBook(r.Author.LatestReleaseURL, release.URL) && !update.restored(r)
				if preserve && update.Preserved != nil {
					*update.Preserved = append(*update.Preserved, digest)
				}
				if preserve || slices.Contains(protectedRows, digest) || covered[digest] && len(aliases[digest]) == 0 && len(otherAliases[digest]) == 0 {
					rows = append(rows, authorReleaseRow{record: r, noMerge: true})
					continue
				}
				if update.BaselineRows != nil && len(update.History) == 0 && observed[digest] > update.BaselineRows[digest] {
					if ((!written && !history.returned[digest]) || observed[digest] > 1) && len(otherAliases[digest]) == 0 {
						rows = append(rows, authorReleaseRow{record: r, noMerge: true})
						continue
					}
				}
			}
			eligible := history.returned[digest] || observed[digest] <= update.BaselineRows[digest] && len(update.Aliases) == 0
			next, updated := planAuthorRelease(r, release, update, digest, obj.revision(), protected[digest], aliases, otherAliases, otherWorks, eligible, claimed, remaining)
			if confirmed[digest] > 1 && len(next) == 1 {
				next[0].noMerge = true
			}
			if updated && update.RecordWrites != nil {
				retired := AuthorReleaseWrite{Before: digest, Separate: next[0].separate}
				for _, restored := range next {
					if !restored.returned {
						continue
					}
					id, err := authorRecordDigest(restored.record)
					if err != nil {
						return nil, err
					}
					retired.Returned = append(retired.Returned, id)
				}
				if len(retired.Returned) > 0 || !slices.ContainsFunc(next, func(row authorReleaseRow) bool { return row.before != "" }) {
					writes = append(writes, retired)
				}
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
			if update.RecordWrites == nil {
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
					writes = append(writes, AuthorReleaseWrite{Before: digest, After: after, OriginalRows: origins,
						Separate: len(group.sources) == 1 && rows[group.sources[0]].separate})
				}
			}
		}
		next := authorGroupRecords(groups)
		if update.Matched != nil {
			*update.Matched = nil
			for _, row := range next {
				if row.Author.Name != authorName || !release.matches(row.Author) {
					continue
				}
				id, err := authorRecordDigest(row)
				if err != nil {
					return nil, err
				}
				*update.Matched = append(*update.Matched, id)
			}
		}
		if update.Observed != nil {
			clear(update.Observed)
			counts, err := authorRowCounts(next, authorName)
			if err != nil {
				return nil, err
			}
			maps.Copy(update.Observed, counts)
			if allowed != nil {
				for digest, count := range observed {
					if count > allowed[digest] {
						update.Observed[digest] -= count - allowed[digest]
					}
				}
			}
			for _, write := range writes {
				delete(update.Observed, write.Before)
				delete(update.Observed, write.After)
			}
		}
		if !changed && len(writes) == 0 && len(groups) == len(records) && (allowed != nil || len(update.Consumed) > 0) {
			return nil, nil
		}
		return next, nil
	}, func(Object, *PutOptions) (func(error) error, error) {
		if update.RecordWrites != nil {
			if initialRows == nil {
				initialRows = observed
			}
			if len(writes) > 0 {
				return update.RecordWrites(writes)
			}
		}
		return nil, nil
	})
	return changed, exists, err
}

func planAuthorRelease(record AuthorRecord, release AuthorRelease, plan AuthorReleaseUpdate, digest, revision string, protected bool,
	aliases, otherAliases map[string][]AuthorReleaseWrite, otherWorks map[string]AuthorReleaseWrite,
	eligible bool, claimed map[string]bool, remaining map[string]int) ([]authorReleaseRow, bool) {
	row := authorReleaseRow{record: record, origins: []authorReleaseOrigin{{Record: record}}, noMerge: protected}
	update := release.Date.After(record.Author.LatestReleaseDate)
	if plan.RecordWrites != nil {
		if remaining != nil && remaining[digest] == 0 {
			row.noMerge = true
			return []authorReleaseRow{row}, false
		}
		if remaining != nil {
			remaining[digest]--
		}
		previous, owned := matchingAuthorWrite(plan.History, digest)
		sameBook := sameAuthorReleaseBook(record.Author.LatestReleaseURL, release.URL)
		if plan.SearchCard && !owned && sameBook {
			return []authorReleaseRow{row}, false
		}
		ownedChoices, separate := aliases[digest]
		if separate {
			row.noMerge = true
			if len(ownedChoices) == 0 {
				return []authorReleaseRow{row}, false
			}
			previous, owned = ownedChoices[0], true
		}
		other, written := otherWorks[digest]
		otherChoices, otherSeparate := otherAliases[digest]
		if otherSeparate {
			row.noMerge = true
			written = len(otherChoices) > 0
			if written {
				other = otherChoices[0]
			}
		}
		if protected && !owned && !written {
			return []authorReleaseRow{row}, false
		}
		if attemptedAt, consumed := plan.Consumed[digest]; consumed &&
			(!owned || attemptedAt == "" || attemptedAt != revision || release.matches(record.Author)) {
			row.noMerge = true
			return []authorReleaseRow{row}, false
		}
		if owned {
			if plan.SearchCard && !update {
				return []authorReleaseRow{row}, false
			}
			if separate {
				aliases[digest] = ownedChoices[1:]
				row.separate = true
			} else if claimed[digest] {
				return []authorReleaseRow{row}, false
			} else {
				claimed[digest] = true
			}
			row.before = digest
			row.origins = previous.OriginalRows
			if len(previous.OriginalRows) == 0 || release.matches(record.Author) {
				return []authorReleaseRow{row}, false
			}
			rows := make([]authorReleaseRow, 0, len(previous.OriginalRows))
			for _, origin := range previous.OriginalRows {
				next := authorReleaseRow{record: origin.Record, origins: []authorReleaseOrigin{origin}, noMerge: row.noMerge, separate: row.separate}
				if origin.Owned && (sameAuthorReleaseBook(origin.Record.Author.LatestReleaseURL, release.URL) ||
					release.Date.After(origin.Record.Author.LatestReleaseDate)) {
					next.record = authorWithRelease(origin.Record, release)
					next.before = digest
				} else {
					next.returned = origin.Owned
					next.origins[0].Owned = false
				}
				rows = append(rows, next)
			}
			return rows, true
		}
		switch {
		case !written && plan.restored(record):
			update = update || sameBook && !release.matches(record.Author)
		case !written && sameBook && (plan.BaselineRows[digest] > 0 || plan.Seen != nil):
			title := record.Author.LatestReleaseTitle
			matched := plan.Seen != nil && slices.Contains(plan.Seen.Matched, digest)
			matchingTitle := title == release.Title || plan.Baseline != nil && title == plan.Baseline.Title || matched
			renamed := matched && release.Date.Equal(record.Author.LatestReleaseDate) && title != release.Title
			matchingCard := plan.Baseline != nil && plan.Baseline.matches(record.Author)
			update = (eligible || plan.BaselineRows == nil && len(plan.History) == 0) &&
				(renamed || update && matchingTitle || matchingCard && !release.matches(record.Author))
		case len(plan.History) > 0 || protected || otherSeparate:
			update = update && (written || eligible)
		}
		if update && (len(plan.History) > 0 || protected || otherSeparate) {
			if otherSeparate {
				otherAliases[digest] = otherChoices[1:]
				row.separate = true
			} else if claimed[digest] {
				return []authorReleaseRow{row}, false
			} else {
				claimed[digest] = true
			}
			if len(other.OriginalRows) > 0 {
				return replaceOtherAuthorWork(record, release, digest, other.OriginalRows, row.noMerge, row.separate), true
			}
		}
		if update {
			row.before = digest
			row.origins[0].Owned = true
		}
	} else if protected {
		return []authorReleaseRow{row}, false
	}
	if update {
		row.record = authorWithRelease(record, release)
	}
	return []authorReleaseRow{row}, update
}

func (plan AuthorReleaseUpdate) restored(record AuthorRecord) bool {
	for _, write := range plan.History {
		if status, confirmed := plan.Consumed[write.After]; write.Superseded || !confirmed || status != "" {
			continue
		}
		for _, origin := range write.OriginalRows {
			if origin.Owned && sameAuthorRecord(origin.Record, record) {
				return true
			}
		}
	}
	return false
}

func (a AuthorReleaseAliases) writesForUpdate(history, rejected []AuthorReleaseWrite) (map[string][]AuthorReleaseWrite, error) {
	aliases := make(map[string][]AuthorReleaseWrite)
	for _, write := range history {
		if write.Separate && !write.Superseded {
			aliases[write.After] = append(aliases[write.After], write)
		}
	}
	rejectedByDigest := authorWritesByDigest(rejected)
	activeAliases := a.forHistory(authorWritesByDigest(history))
	for _, alias := range activeAliases {
		aliases[alias.Predecessor] = nil
	}
	for _, alias := range activeAliases {
		write := alias.Write
		if len(rejectedByDigest) > 0 {
			origins, err := removeRejectedAuthorOrigins(write.OriginalRows, rejectedByDigest, make(map[string]bool))
			if err != nil {
				return nil, err
			}
			write.OriginalRows = origins
		}
		aliases[write.After] = append(aliases[write.After], write)
	}
	return aliases, nil
}

func removeRejectedAuthorOrigins(origins []authorReleaseOrigin, rejected map[string]AuthorReleaseWrite, visited map[string]bool) ([]authorReleaseOrigin, error) {
	var next []authorReleaseOrigin
	for _, origin := range origins {
		if !origin.Owned {
			next = append(next, origin)
			continue
		}
		digest, err := authorRecordDigest(origin.Record)
		if err != nil {
			return nil, err
		}
		before := rejected[digest].OriginalRows
		if previous := origin.Predecessor; previous != nil && rejected[previous.Digest].After != "" {
			digest, before = previous.Digest, []authorReleaseOrigin{previous.Origin}
		}
		if len(before) == 0 || visited[digest] {
			next = append(next, origin)
			continue
		}
		visited[digest] = true
		resolved, err := removeRejectedAuthorOrigins(before, rejected, visited)
		delete(visited, digest)
		if err != nil {
			return nil, err
		}
		next = append(next, resolved...)
	}
	return next, nil
}

func replaceOtherAuthorWork(record AuthorRecord, release AuthorRelease, digest string, origins []authorReleaseOrigin, protected, separate bool) []authorReleaseRow {
	current := AuthorRelease{Date: record.Author.LatestReleaseDate, Title: record.Author.LatestReleaseTitle, URL: record.Author.LatestReleaseURL}
	rows := make([]authorReleaseRow, 0, len(origins))
	for _, origin := range origins {
		next := authorReleaseRow{record: origin.Record, noMerge: protected, separate: separate}
		if origin.Owned {
			if len(origins) > 1 || separate {
				origin.Predecessor = &authorReleasePredecessor{Digest: digest, Origin: origin}
			}
			origin.Record = authorWithRelease(origin.Record, current)
			next.record = authorWithRelease(origin.Record, release)
			next.before = digest
		}
		next.origins = []authorReleaseOrigin{origin}
		rows = append(rows, next)
	}
	return rows
}

func (release AuthorRelease) matches(author book.Author) bool {
	return release.Date.Equal(author.LatestReleaseDate) && release.Title == author.LatestReleaseTitle &&
		(release.URL == author.LatestReleaseURL || sameAuthorReleaseBook(release.URL, author.LatestReleaseURL))
}

func sameAuthorReleaseBook(first, second string) bool {
	if first != "" && book.CleanURL(first) == book.CleanURL(second) {
		return true
	}
	asin := book.AmazonBookASIN(first)
	return asin != "" && asin == book.AmazonBookASIN(second)
}

func (write AuthorReleaseWrite) Equal(other AuthorReleaseWrite) bool {
	return write.Before == other.Before && write.After == other.After && write.Separate == other.Separate && write.Superseded == other.Superseded && slices.Equal(write.Returned, other.Returned) &&
		slices.EqualFunc(write.OriginalRows, other.OriginalRows, sameAuthorReleaseOrigin)
}

func sameAuthorReleaseOrigin(a, b authorReleaseOrigin) bool {
	if (a.Predecessor == nil) != (b.Predecessor == nil) {
		return false
	}
	if a.Predecessor != nil && (a.Predecessor.Digest != b.Predecessor.Digest || !sameAuthorReleaseOrigin(a.Predecessor.Origin, b.Predecessor.Origin)) {
		return false
	}
	return a.Owned == b.Owned && sameAuthorRecord(a.Record, b.Record)
}

func sameAuthorRecord(a, b AuthorRecord) bool {
	left, right := a.Author, b.Author
	return left.Name == right.Name && left.URL == right.URL &&
		left.LatestReleaseTitle == right.LatestReleaseTitle && left.LatestReleaseURL == right.LatestReleaseURL &&
		left.LatestReleaseDate.Equal(right.LatestReleaseDate) && maps.EqualFunc(a.Extra, b.Extra, sameJSONValue)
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
		if history[i].After == digest && !history[i].Superseded {
			return history[i], true
		}
	}
	return AuthorReleaseWrite{}, false
}

func authorWritesByDigest(writes []AuthorReleaseWrite) map[string]AuthorReleaseWrite {
	byDigest := make(map[string]AuthorReleaseWrite, len(writes))
	for _, write := range writes {
		if !write.Superseded {
			byDigest[write.After] = write
		}
	}
	return byDigest
}

func (s *AuthorFileStore) RestoreLatestRelease(ctx context.Context, author string, history []AuthorReleaseWrite) error {
	return s.RestoreLatestReleaseWithReceipt(ctx, author, AuthorReleaseRestore{History: history})
}

type AuthorReleaseRestore struct {
	Retained  [][]AuthorReleaseWrite
	History   []AuthorReleaseWrite
	Previous  map[string]string
	Aliases   AuthorReleaseAliases
	Reconcile func(AuthorRestoreSnapshot) (map[string]string, AuthorReleaseAliases, error)
	Record    func([]string, []string, []AuthorReleaseAlias, string, string) (func(error) error, error)
}

type authorRestorePlan struct {
	byDigest      map[string]AuthorReleaseWrite
	aliasByDigest map[string][]AuthorReleaseWrite
	rejected      map[string]bool
	consumed      map[string]bool
	results       []string
	aliases       []AuthorReleaseAlias
}

func (r AuthorReleaseRestore) plan() authorRestorePlan {
	plan := authorRestorePlan{byDigest: make(map[string]AuthorReleaseWrite), aliasByDigest: make(map[string][]AuthorReleaseWrite),
		rejected: make(map[string]bool), consumed: make(map[string]bool)}
	available := func(digest string) bool {
		_, attempted := r.Previous[digest]
		return !attempted
	}
	availableHistory := make(map[string]AuthorReleaseWrite)
	for _, write := range r.History {
		if write.Superseded {
			plan.rejected[write.After] = true
			continue
		}
		if available(write.After) {
			availableHistory[write.After] = write
			if write.Separate {
				plan.aliasByDigest[write.After] = append(plan.aliasByDigest[write.After], write)
			} else {
				plan.byDigest[write.After] = write
			}
			plan.rejected[write.After] = true
		}
	}
	activeAliases := r.Aliases.forHistory(availableHistory)
	for _, alias := range activeAliases {
		delete(plan.byDigest, alias.Predecessor)
		delete(plan.aliasByDigest, alias.Predecessor)
	}
	for _, alias := range activeAliases {
		if available(alias.Write.After) {
			plan.aliasByDigest[alias.Write.After] = append(plan.aliasByDigest[alias.Write.After], alias.Write)
		}
	}
	return plan
}

func returnedAuthorRows(history []AuthorReleaseWrite) map[string]bool {
	returned := make(map[string]bool)
	for _, write := range history {
		for _, digest := range write.Returned {
			returned[digest] = true
		}
	}
	return returned
}

type authorWriteIndex struct {
	parents          map[string][]string
	active, returned map[string]bool
}

func indexAuthorWrites(histories [][]AuthorReleaseWrite) authorWriteIndex {
	index := authorWriteIndex{parents: make(map[string][]string), active: make(map[string]bool), returned: make(map[string]bool)}
	for _, history := range histories {
		returned := returnedAuthorRows(history)
		maps.Copy(index.returned, returned)
		for _, write := range history {
			if !write.Superseded {
				index.active[write.After] = true
			}
			if write.Before == write.After {
				continue
			}
			if !returned[write.Before] {
				index.parents[write.After] = append(index.parents[write.After], write.Before)
			}
			for _, origin := range write.OriginalRows {
				if origin.Predecessor != nil && !returned[origin.Predecessor.Digest] {
					index.parents[write.After] = append(index.parents[write.After], origin.Predecessor.Digest)
				}
			}
		}
	}
	return index
}

func (index authorWriteIndex) unrestoredAncestors(restores map[string]string, aliases AuthorReleaseAliases) map[string]bool {
	return index.ancestors(func(root string) bool {
		revision, restored := restores[root]
		return (!restored || revision != "") && !slices.ContainsFunc(aliases, func(alias AuthorReleaseAlias) bool { return alias.Predecessor == root })
	})
}

func (index authorWriteIndex) coveredRows(records []AuthorRecord, author string) (map[string]bool, error) {
	if len(index.parents) == 0 {
		return make(map[string]bool), nil
	}
	current, err := authorRowCounts(records, author)
	if err != nil {
		return nil, err
	}
	return index.ancestors(func(root string) bool { return current[root] > 0 }), nil
}

func (index authorWriteIndex) ancestors(include func(string) bool) map[string]bool {
	covered := make(map[string]bool)
	for root := range index.active {
		if !include(root) {
			continue
		}
		visited := map[string]bool{root: true}
		queue := []string{root}
		for len(queue) > 0 {
			digest := queue[0]
			queue = queue[1:]
			for _, parent := range index.parents[digest] {
				if !visited[parent] {
					visited[parent] = true
					covered[parent] = true
					queue = append(queue, parent)
				}
			}
		}
	}
	return covered
}

func (plan authorRestorePlan) restoredPredecessors(records []AuthorRecord, author string, covered map[string]bool) (map[string]bool, error) {
	plan.consumed = make(map[string]bool)
	plan.aliasByDigest = maps.Clone(plan.aliasByDigest)
	for _, record := range records {
		if record.Author.Name != author {
			continue
		}
		digest, err := authorRecordDigest(record)
		if err != nil {
			return nil, err
		}
		write, found := plan.byDigest[digest]
		if aliases, split := plan.aliasByDigest[digest]; split {
			if len(aliases) == 0 {
				continue
			}
			write = aliases[0]
			plan.aliasByDigest[digest] = aliases[1:]
		} else if !found || covered[digest] {
			continue
		}
		for _, origin := range write.OriginalRows {
			if _, err := plan.restoreOrigin(origin, map[string]bool{digest: true}); err != nil {
				return nil, err
			}
		}
	}
	return plan.consumed, nil
}

func (s *AuthorFileStore) RestoreLatestReleaseWithReceipt(ctx context.Context, author string, restore AuthorReleaseRestore) error {
	var plan authorRestorePlan
	return mutateAuthors(ctx, s.store, s.key, defaultMergeRetries, func(records []AuthorRecord, obj Object) ([]AuthorRecord, error) {
		if restore.Reconcile != nil {
			var err error
			restore.Previous, restore.Aliases, err = restore.Reconcile(authorRestoreSnapshot(obj))
			if err != nil {
				return nil, err
			}
		}
		plan = restore.plan()
		if len(plan.byDigest) == 0 && len(plan.aliasByDigest) == 0 {
			return nil, nil
		}
		retained := indexAuthorWrites(restore.Retained)
		covered, err := retained.coveredRows(records, author)
		if err != nil {
			return nil, err
		}
		maps.Copy(covered, retained.unrestoredAncestors(restore.Previous, restore.Aliases))
		predecessors, err := plan.restoredPredecessors(records, author, covered)
		if err != nil {
			return nil, err
		}
		restored := false
		next := make([]AuthorRecord, 0, len(records))
		for _, record := range records {
			if record.Author.Name != author {
				next = append(next, record)
				continue
			}
			digest, err := authorRecordDigest(record)
			if err != nil {
				return nil, err
			}
			if predecessors[digest] || (covered[digest] || plan.consumed[digest]) && len(plan.aliasByDigest[digest]) == 0 {
				next = append(next, record)
				continue
			}
			rows, changed, err := plan.restoreRecord(record, digest, make(map[string]bool))
			if err != nil {
				return nil, err
			}
			if changed && restore.Record != nil {
				for _, result := range rows {
					id, err := authorRecordDigest(result)
					if err != nil {
						return nil, err
					}
					plan.results = append(plan.results, id)
				}
			}
			next = append(next, rows...)
			restored = restored || changed
		}
		if !restored {
			return nil, nil
		}
		sort.SliceStable(next, func(i, j int) bool { return book.AuthorBefore(next[i].Author, next[j].Author) })
		return next, nil
	}, func(obj Object, options *PutOptions) (func(error) error, error) {
		if restore.Record == nil {
			return nil, nil
		}
		options.RestoreID = rand.Text()
		return restore.Record(slices.Sorted(maps.Keys(plan.consumed)), plan.results, plan.aliases, authorRestoreRevision(obj), options.RestoreID)
	})
}

type AuthorRestoreSnapshot struct {
	RestoreID string
	Revision  string
}

func authorRestoreSnapshot(obj Object) AuthorRestoreSnapshot {
	return AuthorRestoreSnapshot{RestoreID: obj.RestoreID, Revision: authorRestoreRevision(obj)}
}

func (s *AuthorFileStore) RestoreStatus(ctx context.Context) (AuthorRestoreSnapshot, error) {
	obj, err := s.store.Get(ctx, s.key)
	if err != nil {
		return AuthorRestoreSnapshot{}, fmt.Errorf("verify restore of %s: %w", s.key, err)
	}
	return authorRestoreSnapshot(obj), nil
}

func authorRestoreRevision(obj Object) string {
	if obj.ETag != "" && obj.VersionID != "" && obj.VersionID != "null" {
		return obj.revision()
	}
	return ""
}

func (plan *authorRestorePlan) restoreRecord(record AuthorRecord, digest string, visited map[string]bool) ([]AuthorRecord, bool, error) {
	previous, found := plan.byDigest[digest]
	if aliases, split := plan.aliasByDigest[digest]; split {
		if len(aliases) == 0 || visited[digest] {
			return []AuthorRecord{record}, false, nil
		}
		previous, found = aliases[0], true
		plan.aliasByDigest[digest] = aliases[1:]
	}
	if !found || len(previous.OriginalRows) == 0 || visited[digest] {
		return []AuthorRecord{record}, false, nil
	}
	visited[digest] = true
	plan.consumed[digest] = true
	defer delete(visited, digest)
	var rows []AuthorRecord
	for _, origin := range previous.OriginalRows {
		restored, err := plan.restoreOrigin(origin, visited)
		if err != nil {
			return nil, false, err
		}
		rows = append(rows, restored...)
	}
	return rows, true, nil
}

func (plan *authorRestorePlan) restoreOrigin(origin authorReleaseOrigin, visited map[string]bool) ([]AuthorRecord, error) {
	if !origin.Owned {
		return []AuthorRecord{origin.Record}, nil
	}
	digest, err := authorRecordDigest(origin.Record)
	if err != nil {
		return nil, err
	}
	if previous := origin.Predecessor; previous != nil {
		if plan.rejected[previous.Digest] {
			plan.consumed[previous.Digest] = true
			return plan.restoreOrigin(previous.Origin, visited)
		}
		plan.aliases = append(plan.aliases, AuthorReleaseAlias{Predecessor: previous.Digest,
			Write: AuthorReleaseWrite{After: digest, OriginalRows: []authorReleaseOrigin{previous.Origin}}})
		return []AuthorRecord{origin.Record}, nil
	}
	restored, _, err := plan.restoreRecord(origin.Record, digest, visited)
	return restored, err
}

func authorRecordDigest(record AuthorRecord) (string, error) {
	body, err := EncodeAuthors([]AuthorRecord{record})
	if err != nil {
		return "", err
	}
	return authorBodyDigest(body), nil
}

func authorBodyDigest(body []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func authorRowCounts(records []AuthorRecord, author string) (map[string]int, error) {
	counts := make(map[string]int)
	for _, record := range records {
		if record.Author.Name == author {
			digest, err := authorRecordDigest(record)
			if err != nil {
				return nil, err
			}
			counts[digest]++
		}
	}
	return counts, nil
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

func mutateAuthors(ctx context.Context, store ObjectStore, key string, maxRetry int, mutate func([]AuthorRecord, Object) ([]AuthorRecord, error),
	beforeWrite func(Object, *PutOptions) (func(error) error, error)) error {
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
		next, err := mutate(records, obj)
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
		options := PutOptions{IfMatch: obj.ETag}
		var finishWrite func(error) error
		if beforeWrite != nil {
			finishWrite, err = beforeWrite(obj, &options)
			if err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			if finishWrite != nil {
				return errors.Join(err, finishWrite(errors.Join(ErrWriteRejected, err)))
			}
			return err
		}
		putErr := store.Put(ctx, key, body, options)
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
