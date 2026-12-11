package checks

import (
	"context"
	"errors"
	"path/filepath"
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

func TestPaperCandidateNotifiesAfterDeleteConflictAndKeepsManualEdit(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	const edited = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814,"Memo":"manual"}]`
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, firstOut := testRunner(&storeBeforePut{ObjectStore: store, key: keys.Paper, run: func() { store.Seed(keys.Paper, edited) }},
		keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); err == nil || len(firstOut.messages) != 0 || mustObject(t, store, keys.Paper) != edited {
		t.Fatalf("unexpected first result: error=%v notifications=%v", err, firstOut.messages)
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); got != edited || len(out.messages) != 1 {
		t.Fatalf("paper=%s notifications=%v", got, out.messages)
	}
	later, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	later.journal = NewCandidateJournal(path)
	if err := later.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); got != edited || len(out.messages) != 0 {
		t.Fatalf("paper=%s later notifications=%v", got, out.messages)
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

func TestKnownKindleDoesNotDeleteMismatchedOrEditedPaper(t *testing.T) {
	for _, change := range []string{"saved Kindle date differs", "paper edited during deletion"} {
		t.Run(change, func(t *testing.T) {
			store, keys := checkFixtures()
			const asin = "B0GT2KKGD7"
			original := `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
			store.Seed(keys.Paper, original)
			hit := sampleKindleHit()
			kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
			paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
			catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
			const savedKindle = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18T00:00:00Z"}]`
			store.Seed(keys.Notified, savedKindle)
			var objectStore storage.ObjectStore = store
			want := original
			if change == "saved Kindle date differs" {
				store.Seed(keys.Upcoming, strings.Replace(savedKindle, "2026-12-18", "2026-12-25", 1))
			} else {
				store.Seed(keys.Upcoming, savedKindle)
				want = strings.Replace(original, `"CurrentPrice":814`, `"CurrentPrice":814,"Memo":"manual"`, 1)
				objectStore = &storeBeforePut{ObjectStore: store, key: keys.Paper, run: func() { store.Seed(keys.Paper, want) }}
			}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(objectStore, keys, catalog)
			first.journal = NewCandidateJournal(path)
			err := first.Run(t.Context(), PaperToKindle)
			if change == "saved Kindle date differs" && err != nil || change == "paper edited during deletion" && !errors.Is(err, storage.ErrTargetChanged) {
				t.Fatalf("first run: %v", err)
			}
			second, out := testRunner(store, keys, catalog)
			second.journal = NewCandidateJournal(path)
			if err := second.Run(t.Context(), PaperToKindle); err != nil {
				t.Fatal(err)
			}
			if got := mustObject(t, store, keys.Paper); got != want || len(out.messages) != 0 {
				t.Fatalf("paper=%s notifications=%v", got, out.messages)
			}
		})
	}
}

type storeEditingOnLastPaperDelete struct {
	*storage.MemStore
	key, edited string
	puts        int
}

func (s *storeEditingOnLastPaperDelete) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if key == s.key && s.puts < 4 {
		s.puts++
		if s.puts == 4 {
			s.Seed(s.key, s.edited)
		}
		return storage.ErrPreconditionFailed
	}
	return s.MemStore.Put(ctx, key, data, opts)
}

func TestPaperComparisonSurvivesExhaustedDeleteRetries(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	const edited = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814,"Memo":"manual"}]`
	store.Seed(keys.Paper, original)
	const saved = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18T00:00:00Z"}]`
	store.Seed(keys.Notified, saved)
	store.Seed(keys.Upcoming, saved)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(&storeEditingOnLastPaperDelete{MemStore: store, key: keys.Paper, edited: edited}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrPreconditionFailed) {
		t.Fatalf("first run error=%v", err)
	}
	other := kindle
	other.ASIN = "B0HH8R286V"
	paper.Editions = []amazon.Edition{other.Edition}
	otherSaved := strings.Replace(saved, kindle.ASIN, other.ASIN, 1)
	store.Seed(keys.Notified, otherSaved)
	store.Seed(keys.Upcoming, otherSaved)
	restarted, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{asin: paper, other.ASIN: other}})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrTargetChanged) {
		t.Fatalf("restart comparison error=%v", err)
	}
	if err := restarted.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); got != edited || len(out.messages) != 0 {
		t.Fatalf("paper=%s notifications=%v", got, out.messages)
	}
}

func TestPaperDeleteRechecksMatchingKindleOnEachAttempt(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	const edited = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814},{"ASIN":"B0GT2KKGD8","Title":"manual"}]`
	store.Seed(keys.Paper, original)
	const saved = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18T00:00:00Z"}]`
	store.Seed(keys.Notified, saved)
	store.Seed(keys.Upcoming, saved)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	change := &storeBeforePut{ObjectStore: store, key: keys.Paper, run: func() {
		store.Seed(keys.Upcoming, "[]")
		store.Seed(keys.Paper, edited)
	}}
	r, out := testRunner(change, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	if err := r.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); got != edited || len(out.messages) != 0 {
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
	if paper := mustObject(t, store, keys.Paper); paper != "[]" || !strings.Contains(mustObject(t, store, keys.Upcoming), "existing") ||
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
