package checks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

func sampleKindleHit() amazon.SearchHit {
	price := 773
	return amazon.SearchHit{Edition: amazon.Edition{ASIN: "B0HN1P7RV5", Format: "kindle"},
		Title: "新刊", Authors: []string{"篠浦知螺"}, ReleaseDate: "2026-12-18", PriceYen: &price}
}

func TestLinkedEditionUsesProductMetadataInsteadOfOtherCardsTitleAndAuthor(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	product := amazon.Product{Edition: hit.Edition, Title: hit.Title, Authors: hit.Authors, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	hit.LinkedEdition = true
	hit.Title = "除外対象の別版"
	hit.Authors = []string{"別の作者"}
	r, out := testRunner(store, keys, testCatalog{
		hits: map[string][]amazon.SearchHit{"kindle": {hit}}, products: map[string]amazon.Product{hit.ASIN: product},
	})
	if err := r.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Upcoming); !strings.Contains(got, product.Title) || !strings.Contains(got, hit.ASIN) || len(out.messages) != 1 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func TestCandidateRecoversAfterRestartWithoutRediscovery(t *testing.T) {
	for _, failure := range []string{"upcoming", "notified", "notified response lost"} {
		t.Run(failure, func(t *testing.T) {
			store, keys := checkFixtures()
			var failing storage.ObjectStore
			switch failure {
			case "upcoming":
				failing = &failPutOnce{ObjectStore: store, key: keys.Upcoming}
			case "notified":
				failing = &failPutOnce{ObjectStore: store, key: keys.Notified}
			default:
				failing = &storeLosingPutResponse{ObjectStore: store, key: keys.Notified}
			}
			hit := sampleKindleHit()
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, firstOut := testRunner(failing, keys,
				testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); err == nil || len(firstOut.messages) != 0 {
				t.Fatalf("first run error=%v messages=%v", err, firstOut.messages)
			}
			restarted, out := testRunner(store, keys, testCatalog{})
			restarted.journal = NewCandidateJournal(path)
			for range 2 {
				if err := restarted.Run(t.Context(), NewRelease); err != nil {
					t.Fatal(err)
				}
			}
			for _, key := range []string{keys.Authors, keys.Upcoming, keys.Notified} {
				if body := mustObject(t, store, key); !strings.Contains(body, hit.ASIN) {
					t.Errorf("missing %s in %s: %s", hit.ASIN, key, body)
				}
			}
			if len(out.messages) != 1 || !strings.Contains(out.messages[0], hit.ASIN) {
				t.Fatalf("messages=%v", out.messages)
			}
		})
	}
}

type etagOnlyStore struct{ storage.ObjectStore }

func (s etagOnlyStore) Get(ctx context.Context, key string) (storage.Object, error) {
	object, err := s.ObjectStore.Get(ctx, key)
	object.VersionID = ""
	return object, err
}

type rejectUpcomingStore struct{ storage.ObjectStore }

func (s rejectUpcomingStore) Put(ctx context.Context, key string, body []byte, opts storage.PutOptions) error {
	if key == ObjectKeys().Upcoming {
		return storage.ErrWriteRejected
	}
	return s.ObjectStore.Put(ctx, key, body, opts)
}

func TestCandidateRetriesRejectedWriteWithoutVersionID(t *testing.T) {
	store, keys := checkFixtures()
	unversioned := etagOnlyStore{ObjectStore: store}
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(rejectUpcomingStore{ObjectStore: unversioned}, keys,
		testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || len(out.messages) != 0 {
		t.Fatalf("run error=%v notifications=%v", err, out.messages)
	}
	restarted, out := testRunner(unversioned, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if body := mustObject(t, store, keys.Upcoming); !strings.Contains(body, hit.ASIN) || len(out.messages) != 1 {
		t.Fatalf("upcoming=%s notifications=%v", body, out.messages)
	}
}

func TestCandidateDoesNotRestoreDeletedWriteWithSameETag(t *testing.T) {
	store, keys := checkFixtures()
	unversioned := etagOnlyStore{ObjectStore: store}
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	failure := &failPutOnce{ObjectStore: unversioned, key: keys.Upcoming, cause: io.ErrUnexpectedEOF}
	first, _ := testRunner(failure, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); err == nil {
		t.Fatal("expected ambiguous write failure")
	}
	if first.journal.state.Pending[hit.ASIN].UpcomingRevision == "" {
		t.Fatal("missing write attempt")
	}
	seedBook := storage.NewBookFileStore(unversioned, keys.Upcoming)
	if _, err := seedBook.InsertIfMissing(t.Context(), first.journal.state.Pending[hit.ASIN].Kindle.Book); err != nil {
		t.Fatal(err)
	}
	store.Seed(keys.Upcoming, "[]")
	restarted, out := testRunner(unversioned, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err == nil || !strings.Contains(err.Error(), "cannot verify prior Upcoming write") {
		t.Fatalf("unexpected result: %v", err)
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" || len(out.messages) != 0 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func TestCandidateResumesUnsentNotificationAfterJournalRename(t *testing.T) {
	for _, name := range []string{"ready", "started"} {
		t.Run(name, func(t *testing.T) { testUnsentNotificationAfterJournalRename(t, name == "started") })
	}
}

func testUnsentNotificationAfterJournalRename(t *testing.T, started bool) {
	t.Helper()
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(store, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("directory sync failed")
	first.journal.syncDir = func(dir string) error {
		var onDisk candidateState
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &onDisk); err != nil {
			return err
		}
		if pending := onDisk.Pending[hit.ASIN]; pending.NotificationReady && pending.NotificationStarted == started {
			if started {
				rollback, err := filepath.Glob(filepath.Join(dir, ".candidates-*"))
				if err != nil || len(rollback) != 1 {
					t.Fatalf("rollback files=%v error=%v", rollback, err)
				}
				data, err := os.ReadFile(rollback[0])
				if err != nil || !strings.Contains(string(data), `"NotificationReady":true`) ||
					strings.Contains(string(data), `"NotificationStarted":true`) {
					t.Fatalf("rollback=%s error=%v", data, err)
				}
			}
			return syncErr
		}
		return syncJournalDirectory(dir)
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, syncErr) || len(out.messages) != 0 {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	for range 2 {
		if err := restarted.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
	}
	if len(out.messages) != 1 || !strings.Contains(out.messages[0], hit.ASIN) {
		t.Fatalf("notifications=%v", out.messages)
	}
}

func TestCandidateRecoversWhenJournalFailedBeforeAnyPut(t *testing.T) {
	store, keys := checkFixtures()
	unversioned := etagOnlyStore{ObjectStore: store}
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(unversioned, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("directory sync failed")
	first.journal.syncDir = func(dir string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), `"UpcomingRevision":"etag:`) {
			return syncErr
		}
		return syncJournalDirectory(dir)
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, syncErr) || len(out.messages) != 0 ||
		mustObject(t, store, keys.Upcoming) != "[]" {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	restarted, out := testRunner(unversioned, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
		t.Fatalf("restart error=%v notifications=%v", err, out.messages)
	}
}

func TestCandidateDoesNotResendNotificationWithUnknownOutcome(t *testing.T) {
	store, keys := checkFixtures()
	path := filepath.Join(t.TempDir(), "candidates.json")
	runner, out := testRunner(store, keys, testCatalog{})
	runner.journal = NewCandidateJournal(path)
	hit := sampleKindleHit()
	pending := candidateWork{Kind: NewRelease, Author: hit.Authors[0], NotificationReady: true, NotificationStarted: true}
	pending.Kindle.Book.ASIN = hit.ASIN
	if err := runner.savePending(pending); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if len(out.messages) != 0 || !runner.journal.state.Seen[hit.ASIN] || len(runner.journal.state.Pending) != 0 {
		t.Fatalf("notifications=%v state=%+v", out.messages, runner.journal.state)
	}
}

func TestCandidateResumesLatestReleaseUpdatesForCoauthors(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者A", "作者B"}
	path := filepath.Join(t.TempDir(), "candidates.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failing := &failPutOnce{ObjectStore: store, key: keys.Notified}
	first, firstOut := testRunner(&storeBeforePut{ObjectStore: failing, key: keys.Notified, run: cancel}, keys,
		testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(ctx, NewRelease); err == nil || len(firstOut.messages) != 0 {
		t.Fatalf("first run error=%v notifications=%v", err, firstOut.messages)
	}
	onDisk := NewCandidateJournal(path)
	if err := onDisk.load(); err != nil {
		t.Fatal(err)
	}
	if pending := onDisk.state.Pending[hit.ASIN]; pending.Author != "作者A" || !slices.Equal(pending.Coauthors, []string{"作者B"}) {
		t.Fatalf("stored candidate=%+v", pending)
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	authors, err := restarted.authors.Authors(t.Context())
	if err != nil || len(authors) != 2 || len(out.messages) != 1 {
		t.Fatalf("authors=%v error=%v notifications=%v", authors, err, out.messages)
	}
	for _, author := range authors {
		if !strings.Contains(author.LatestReleaseURL, hit.ASIN) {
			t.Fatalf("author not updated: %+v", author)
		}
	}
}

func TestPendingPaperCandidateKeepsAuthorFoundByNewRelease(t *testing.T) {
	for _, tc := range []struct {
		name, newDate string
		started       bool
	}{
		{"same release", "2026-12-18", false},
		{"earlier release with new title", "2026-12-15", false},
		{"notification already started", "2026-12-18", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testPendingPaperAuthorUpdate(t, tc.newDate, tc.started) })
	}
}

func testPendingPaperAuthorUpdate(t *testing.T, newDate string, started bool) {
	t.Helper()
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, firstOut := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming}, keys,
		testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); err == nil || len(firstOut.messages) != 0 {
		t.Fatalf("first error=%v notifications=%v", err, firstOut.messages)
	}
	dateChanged := newDate != hit.ReleaseDate
	staleHit := hit
	newCatalog := testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}}
	if dateChanged {
		store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"`+newDate+`T00:00:00Z","CurrentPrice":814}]`)
		hit.ReleaseDate, hit.Title = newDate, "訂正後の題名"
		kindle.ReleaseDate, kindle.Title, kindle.Authors = newDate, hit.Title, hit.Authors
		newCatalog = testCatalog{
			hits:     map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}},
			products: map[string]amazon.Product{kindle.ASIN: kindle},
		}
	}
	if started {
		pending := first.journal.state.Pending[hit.ASIN]
		pending.UpcomingSaved = true
		pending.NotificationReady, pending.NotificationStarted = true, true
		for _, key := range []string{keys.Upcoming, keys.Notified} {
			if _, err := storage.NewBookFileStore(store, key).InsertIfMissing(t.Context(), pending.Kindle.Book); err != nil {
				t.Fatal(err)
			}
		}
		if err := first.savePending(pending); err != nil {
			t.Fatal(err)
		}
	}
	newRelease, newOut := testRunner(store, keys, newCatalog)
	newRelease.journal = NewCandidateJournal(path)
	if err := newRelease.Run(t.Context(), NewRelease); err != nil || len(newOut.messages) != 0 {
		t.Fatalf("new release error=%v notifications=%v", err, newOut.messages)
	}
	if dateChanged {
		newRelease.catalog = testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {staleHit}}}
		if err := newRelease.Run(t.Context(), NewRelease); err != nil || len(newOut.messages) != 0 {
			t.Fatalf("stale search card error=%v notifications=%v", err, newOut.messages)
		}
	}
	resumed, out := testRunner(store, keys, testCatalog{})
	resumed.journal = NewCandidateJournal(path)
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	wantNotice := !dateChanged && !started
	if got := mustObject(t, store, keys.Authors); !strings.Contains(got, hit.ASIN) ||
		!strings.Contains(got, newDate) || !strings.Contains(got, hit.Title) ||
		wantNotice && len(out.messages) != 1 || !wantNotice && len(out.messages) != 0 {
		t.Fatalf("authors=%s notifications=%v", got, out.messages)
	}
}

func TestCandidateDoesNotRetryAnAmbiguousWriteEvenOnSameVersion(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming, cause: io.ErrUnexpectedEOF}, keys,
		testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); err == nil {
		t.Fatal("expected ambiguous write failure")
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err == nil || !strings.Contains(err.Error(), "cannot verify prior Upcoming write") {
		t.Fatalf("restart error=%v", err)
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" || len(out.messages) != 0 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func TestPaperEditDoesNotDiscardAmbiguousUpcomingWrite(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	const edited = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814,"Memo":"manual"}]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, firstOut := testRunner(&storeLosingUpcomingWriteAndRead{ObjectStore: store, key: keys.Upcoming}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); err == nil || len(firstOut.messages) != 0 ||
		!strings.Contains(mustObject(t, store, keys.Upcoming), kindle.ASIN) {
		t.Fatalf("first error=%v notifications=%v", err, firstOut.messages)
	}
	store.Seed(keys.Paper, edited)
	store.Seed(keys.Upcoming, "[]")
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	for range 2 {
		if err := restarted.Run(t.Context(), PaperToKindle); err == nil || !strings.Contains(err.Error(), "cannot verify prior Upcoming write") {
			t.Fatalf("restart error=%v", err)
		}
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" || len(out.messages) != 0 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func TestPaperNotificationReadyRechecksReleaseDate(t *testing.T) {
	for _, tc := range []struct {
		originalDate string
		releaseDate  string
		wantNotice   bool
	}{
		{"2026-12-18T00:00:00Z", "2026-12-21T00:00:00Z", false},
		{"2026-12-18T00:00:00Z", "2026-12-18T00:00:00+09:00", true},
		{"", "2026-12-18T00:00:00Z", true},
	} {
		t.Run(tc.originalDate+"_"+tc.releaseDate, func(t *testing.T) {
			testPaperNotificationReadyAfterEdit(t, tc.originalDate, tc.releaseDate, tc.wantNotice)
		})
	}
}

func testPaperNotificationReadyAfterEdit(t *testing.T, originalDate, releaseDate string, wantNotice bool) {
	t.Helper()
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const paperRecord = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"DATE","CurrentPrice":PRICE}]`
	original := strings.NewReplacer("DATE", originalDate, "PRICE", "814").Replace(paperRecord)
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, ReleaseDate: hit.ReleaseDate, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, firstOut := testRunner(store, keys, catalog)
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("directory sync failed")
	first.journal.syncDir = func(dir string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), `"NotificationReady":true`) {
			return syncErr
		}
		return syncJournalDirectory(dir)
	}
	if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, syncErr) || len(firstOut.messages) != 0 {
		t.Fatalf("first error=%v notifications=%v", err, firstOut.messages)
	}
	edited := strings.NewReplacer("DATE", releaseDate, "PRICE", "880").Replace(paperRecord)
	store.Seed(keys.Paper, edited)
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), PaperToKindle); err != nil ||
		wantNotice && (len(out.messages) != 1 || !strings.Contains(out.messages[0], "880円")) ||
		!wantNotice && len(out.messages) != 0 {
		t.Fatalf("restart error=%v notifications=%v", err, out.messages)
	}
	if got := mustObject(t, store, keys.Paper); got != edited {
		t.Fatalf("paper=%s", got)
	}
}

type storeLosingPutResponse struct {
	storage.ObjectStore
	key string
}

func (s *storeLosingPutResponse) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	err := s.ObjectStore.Put(ctx, key, data, opts)
	if err == nil && key == s.key {
		s.key = ""
		return errors.New("write response lost")
	}
	return err
}

func TestResumeDoesNotRestoreUpcomingDeletedDuringPartialSave(t *testing.T) {
	for _, failure := range []string{"notified write failed", "upcoming response lost"} {
		t.Run(failure, func(t *testing.T) {
			testUpcomingDeletedDuringPartialSave(t, failure == "upcoming response lost")
		})
	}
}

func testUpcomingDeletedDuringPartialSave(t *testing.T, responseLost bool) {
	t.Helper()
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	catalog := testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}}
	var failing storage.ObjectStore = &failPutOnce{ObjectStore: store, key: keys.Notified}
	if responseLost {
		failing = &storeLosingPutResponse{ObjectStore: store, key: keys.Upcoming}
	}
	r, firstOut := testRunner(failing, keys, catalog)
	r.journal = NewCandidateJournal(path)
	err := r.Run(t.Context(), NewRelease)
	if !strings.Contains(mustObject(t, store, keys.Upcoming), hit.ASIN) ||
		(responseLost && (err != nil || len(firstOut.messages) != 1)) ||
		(!responseLost && (err == nil || len(firstOut.messages) != 0)) {
		t.Fatalf("first run error=%v notifications=%v", err, firstOut.messages)
	}
	store.Seed(keys.Upcoming, "[]")
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if body := mustObject(t, store, keys.Upcoming); body != "[]" || len(out.messages) != 0 {
		t.Fatalf("upcoming=%s notifications=%v", body, out.messages)
	}
}

type storeLosingUpcomingWriteAndRead struct {
	storage.ObjectStore
	key          string
	readWillFail bool
	responseLost bool
}

func (s *storeLosingUpcomingWriteAndRead) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key && s.readWillFail {
		s.readWillFail = false
		return storage.Object{}, errors.New("read after write unavailable")
	}
	return s.ObjectStore.Get(ctx, key)
}

func (s *storeLosingUpcomingWriteAndRead) Put(ctx context.Context, key string, body []byte, opts storage.PutOptions) error {
	err := s.ObjectStore.Put(ctx, key, body, opts)
	if err == nil && key == s.key && !s.responseLost {
		s.readWillFail, s.responseLost = true, true
		return errors.New("write response lost")
	}
	return err
}

func TestExpiredUnverifiedWriteCannotRestoreARescheduledCandidate(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	catalog := testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}}
	first, out := testRunner(&storeLosingUpcomingWriteAndRead{ObjectStore: store, key: keys.Upcoming}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); err == nil || len(out.messages) != 0 || !strings.Contains(mustObject(t, store, keys.Upcoming), hit.ASIN) {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	store.Seed(keys.Upcoming, "[]")
	hit.ReleaseDate = "2026-12-25"
	catalog.hits["kindle"] = []amazon.SearchHit{hit}
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	restarted.now = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
	for range 2 {
		if err := restarted.Run(t.Context(), NewRelease); err == nil || !strings.Contains(err.Error(), "cannot verify prior Upcoming write") {
			t.Fatalf("expected unresolved write, got %v", err)
		}
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" || len(out.messages) != 0 || len(restarted.journal.state.Pending) != 1 {
		t.Fatalf("upcoming=%s notifications=%v pending=%v", got, out.messages, restarted.journal.state.Pending)
	}
}

func TestPaperRemovedOrRescheduledBeforeResumeDiscardsStaleWork(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"removed", "[]"},
		{"rescheduled", `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-26T00:00:00Z","CurrentPrice":814}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, keys := checkFixtures()
			const asin = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
			hit := sampleKindleHit()
			kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
			paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
			path := filepath.Join(t.TempDir(), "candidates.json")
			r, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming}, keys,
				testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); err == nil {
				t.Fatal("expected failed Upcoming write")
			}
			store.Seed(keys.Paper, tc.body)
			restarted, out := testRunner(store, keys, testCatalog{})
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), PaperToKindle); err != nil {
				t.Fatal(err)
			}
			if mustObject(t, store, keys.Paper) != tc.body || mustObject(t, store, keys.Upcoming) != "[]" ||
				mustObject(t, store, keys.Notified) != "[]" || len(out.messages) != 0 || len(restarted.journal.state.Pending) != 0 {
				t.Fatal("stale work changed candidate data")
			}
		})
	}
}

func TestPostponedReleaseDoesNotRestoreRemovedCandidateAfterRestart(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(store, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	store.Seed(keys.Upcoming, "[]")
	hit.ReleaseDate = "2026-12-25"
	restarted, out := testRunner(store, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	restarted.journal = NewCandidateJournal(path)
	restarted.now = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
	for range 2 {
		if err := restarted.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" || len(out.messages) != 0 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func TestCandidateJournalSerializesRunnersUsingSamePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "candidates.json")
	first := NewCandidateJournal(path)
	second := NewCandidateJournal(path)
	unlock, err := first.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if competing, err := second.lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		if competing != nil {
			competing()
		}
		unlock()
		t.Fatalf("a second runner did not wait for the locked journal: %v", err)
	}
	unlock()
	release, err := second.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release()
}

type storeBeforePut struct {
	storage.ObjectStore
	key string
	run func()
}

type rejectedCandidateStore struct {
	storage.ObjectStore
	key, asin string
}

type storeWithFailedUpcomingRead struct {
	storage.ObjectStore
	key         string
	reads, puts int
}

type storeWithDifferentUpcomingAfterWrite struct {
	*storage.MemStore
	key, body string
}

func (s storeWithDifferentUpcomingAfterWrite) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if key == s.key {
		s.Seed(key, s.body)
		return errors.New("write response lost")
	}
	return s.MemStore.Put(ctx, key, data, opts)
}

func TestDifferentUpcomingCannotConfirmAnUnacknowledgedWrite(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	const manual = `[{"ASIN":"B0HN1P7RV5","Title":"手動変更","ReleaseDate":"2026-12-18T00:00:00Z"}]`
	branch := storeWithDifferentUpcomingAfterWrite{MemStore: store, key: keys.Upcoming, body: manual}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(branch, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); err == nil || len(out.messages) != 0 || mustObject(t, store, keys.Notified) != "[]" {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	if pending, exists := first.journal.state.Pending[hit.ASIN]; !exists || pending.UpcomingSaved {
		t.Fatal("a different record was treated as the confirmed write")
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Upcoming); got != manual || len(out.messages) != 0 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func (s *storeWithFailedUpcomingRead) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key {
		s.reads++
		if s.reads == 3 {
			return storage.Object{}, errors.New("read failed before PUT")
		}
	}
	obj, err := s.ObjectStore.Get(ctx, key)
	obj.VersionID = ""
	return obj, err
}

func (s *storeWithFailedUpcomingRead) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if key == s.key {
		s.puts++
	}
	return s.ObjectStore.Put(ctx, key, data, opts)
}

func TestCandidateRetriesAfterReadFailedBeforeAnyWrite(t *testing.T) {
	store, keys := checkFixtures()
	failing := &storeWithFailedUpcomingRead{ObjectStore: store, key: keys.Upcoming}
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	r, out := testRunner(failing, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), NewRelease); err == nil || failing.puts != 0 || len(out.messages) != 0 {
		t.Fatalf("error=%v puts=%d notifications=%v", err, failing.puts, out.messages)
	}
	restarted, out := testRunner(failing, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Upcoming); !strings.Contains(got, hit.ASIN) || failing.puts != 1 || len(out.messages) != 1 {
		t.Fatalf("upcoming=%s puts=%d notifications=%v", got, failing.puts, out.messages)
	}
}

func (s rejectedCandidateStore) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if s.key == key && strings.Contains(string(data), s.asin) {
		return storage.ErrPreconditionFailed
	}
	return s.ObjectStore.Put(ctx, key, data, opts)
}

func TestRejectedCandidateRetriesAfterAnotherCandidateIsSaved(t *testing.T) {
	store, keys := checkFixtures()
	first, second := sampleKindleHit(), sampleKindleHit()
	second.ASIN = "B0HH8R286V"
	path := filepath.Join(t.TempDir(), "candidates.json")
	failing := rejectedCandidateStore{ObjectStore: store, key: keys.Upcoming, asin: first.ASIN}
	r, out := testRunner(failing, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {first, second}}})
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrPreconditionFailed) ||
		len(out.messages) != 1 || !strings.Contains(out.messages[0], second.ASIN) {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Upcoming); !strings.Contains(got, first.ASIN) || !strings.Contains(got, second.ASIN) ||
		len(out.messages) != 1 || !strings.Contains(out.messages[0], first.ASIN) {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func (s *storeBeforePut) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if s.key == key && s.run != nil {
		action := s.run
		s.run = nil
		action()
	}
	return s.ObjectStore.Put(ctx, key, data, opts)
}

type catalogBeforeProduct struct {
	testCatalog
	before func(string)
}

func (c catalogBeforeProduct) Product(ctx context.Context, asin string) (amazon.Product, error) {
	c.before(asin)
	return c.testCatalog.Product(ctx, asin)
}

func TestPaperEditDuringAmazonLookupIsPreserved(t *testing.T) {
	for _, alreadySaved := range []bool{false, true} {
		name := "new Kindle"
		if alreadySaved {
			name = "already saved Kindle"
		}
		t.Run(name, func(t *testing.T) {
			store, keys := checkFixtures()
			const asin = "B0GT2KKGD7"
			const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
			const edited = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814,"Memo":"manual"}]`
			store.Seed(keys.Paper, original)
			hit := sampleKindleHit()
			if alreadySaved {
				const saved = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18T00:00:00Z"}]`
				store.Seed(keys.Upcoming, saved)
				store.Seed(keys.Notified, saved)
			}
			kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
			paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
			catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
			runner, out := testRunner(store, keys, catalog)
			runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) {
				if id == asin {
					store.Seed(keys.Paper, edited)
				}
			}}
			err := runner.Run(t.Context(), PaperToKindle)
			if alreadySaved && err != nil || !alreadySaved && !errors.Is(err, storage.ErrTargetChanged) {
				t.Fatalf("check error=%v", err)
			}
			if got := mustObject(t, store, keys.Paper); got != edited || len(out.messages) != 0 ||
				!alreadySaved && mustObject(t, store, keys.Upcoming) != "[]" {
				t.Fatalf("paper=%s notifications=%v", got, out.messages)
			}
		})
	}
}

func TestPaperIsKeptWhenUpcomingIsRemovedDuringNotifiedWrite(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	change := &storeBeforePut{ObjectStore: store, key: keys.Notified, run: func() { store.Seed(keys.Upcoming, "[]") }}
	r, out := testRunner(change, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	if err := r.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); got != original || mustObject(t, store, keys.Upcoming) != "[]" || len(out.messages) != 0 {
		t.Fatalf("paper=%s notifications=%v", got, out.messages)
	}
}

func TestPaperPriceFillRefusesConcurrentManualEdit(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z"}]`
	const edited = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"manual"}]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paperPrice := 814
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, PriceYen: &paperPrice, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	change := &storeBeforePut{ObjectStore: store, key: keys.Paper, run: func() { store.Seed(keys.Paper, edited) }}
	first, firstOut := testRunner(change, keys, catalog)
	if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrTargetChanged) {
		t.Fatalf("first run error=%v", err)
	}
	if got := mustObject(t, store, keys.Paper); got != edited || len(firstOut.messages) != 0 {
		t.Fatalf("paper=%s notifications=%v", got, firstOut.messages)
	}
	path := filepath.Join(t.TempDir(), "candidates.json")
	if err := os.WriteFile(path, []byte(`{"RetainedPaper":{"B0GT2KKGD7":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); !strings.Contains(got, `"Memo": "manual"`) ||
		!strings.Contains(got, `"CurrentPrice": 814`) || len(out.messages) != 1 {
		t.Fatalf("paper=%s notifications=%v", got, out.messages)
	}
}

func TestPaperCandidateDoesNotNotifyForExistingUpcoming(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z"}]`)
	store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"existing"}]`)
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: "B0GT2KKGD7", Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	runner, outputs := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{paper.ASIN: paper, kindle.ASIN: kindle}})
	if err := runner.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if paper := mustObject(t, store, keys.Paper); !strings.Contains(paper, "B0GT2KKGD7") || !strings.Contains(mustObject(t, store, keys.Upcoming), "existing") ||
		!strings.Contains(mustObject(t, store, keys.Notified), hit.ASIN) || len(outputs.messages) != 0 {
		t.Fatalf("paper=%s notifications=%v", paper, outputs.messages)
	}
}

func TestLoadConfigIgnoresFieldsUnusedByTheCommand(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.CheckerConfig, `{"salEChecker":{"Enabled":true,"GistID":"sale","GistFilename":"sale.md","SaleThreshold":"bad"},"NewReleaseChecker":{"Enabled":false},"PaperToKindleChecker":{"GistID":77}}`)
	settings, err := LoadConfig(t.Context(), store, keys.CheckerConfig, Sale, true)
	if err != nil || settings.SaleChecker.GistID != "sale" {
		t.Fatalf("settings=%+v error=%v", settings, err)
	}
	if _, err := LoadConfig(t.Context(), store, keys.CheckerConfig, Sale, false); err == nil {
		t.Fatal("sale accepted an invalid sale threshold")
	}
	settings, err = LoadConfig(t.Context(), store, keys.CheckerConfig, NewRelease, false)
	if err != nil || Enabled(settings, NewRelease) {
		t.Fatalf("settings=%+v error=%v", settings, err)
	}
	store.Seed(keys.CheckerConfig, `{"NewReleaseChecker":{"Enabled":true,"GistID":"authors","GistFilename":"authors.md","MinPrice":221},"PaperToKindleChecker":{"GistID":77}}`)
	settings, err = LoadConfig(t.Context(), store, keys.CheckerConfig, NewRelease, false)
	if err != nil || !Enabled(settings, NewRelease) || settings.PaperGistError == nil {
		t.Fatalf("settings=%+v error=%v", settings, err)
	}
}
