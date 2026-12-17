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
	"syscall"
	"testing"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

func sampleKindleHit() amazon.SearchHit {
	price := 773
	return amazon.SearchHit{Edition: amazon.Edition{ASIN: "B0HN1P7RV5", Format: "kindle"},
		Title: "新刊", Authors: []string{"篠浦知螺"}, ReleaseDate: "2026-12-18", PriceYen: &price}
}

func confirmedHitCatalog(hit amazon.SearchHit) testCatalog {
	return testCatalog{products: map[string]amazon.Product{hit.ASIN: {
		Edition: hit.Edition, Title: hit.Title, Authors: hit.Authors, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen,
	}}}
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
			restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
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
	restarted, out := testRunner(unversioned, keys, confirmedHitCatalog(hit))
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if body := mustObject(t, store, keys.Upcoming); !strings.Contains(body, hit.ASIN) || len(out.messages) != 1 {
		t.Fatalf("upcoming=%s notifications=%v", body, out.messages)
	}
}

func TestCandidateRecoversRejectedPutEvenIfJournalRestoreFails(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	putCalled := false
	wrapper := &storeBeforePut{
		ObjectStore: rejectUpcomingStore{ObjectStore: store}, key: keys.Upcoming,
		run: func() { putCalled = true },
	}
	first, out := testRunner(wrapper, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	restoreErr := errors.New("restore rename failed")
	first.journal.rename = func(from, to string) error {
		if putCalled && to == path {
			return restoreErr
		}
		return os.Rename(from, to)
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, restoreErr) || !putCalled ||
		len(out.messages) != 0 || mustObject(t, store, keys.Upcoming) != "[]" {
		t.Fatalf("first error=%v PUT=%v notifications=%v", err, putCalled, out.messages)
	}
	if _, err := os.Stat(path + ".request-unsent"); err != nil {
		t.Fatal(err)
	}
	restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
	restarted.journal = NewCandidateJournal(path)
	for range 2 {
		if err := restarted.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustObject(t, store, keys.Upcoming); !strings.Contains(got, hit.ASIN) || len(out.messages) != 1 {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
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
	for _, tc := range []struct {
		name                  string
		started, restoreFails bool
	}{
		{"ready", false, false},
		{"started", true, false},
		{"start and restore fail", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) { testUnsentNotificationAfterJournalRename(t, tc.started, tc.restoreFails) })
	}
}

func testUnsentNotificationAfterJournalRename(t *testing.T, started, restoreFails bool) {
	t.Helper()
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(store, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("directory sync failed")
	restoreErr := errors.New("restore rename failed")
	syncFailed := false
	first.journal.rename = func(from, to string) error {
		if restoreFails && syncFailed && to == path {
			return restoreErr
		}
		return os.Rename(from, to)
	}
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
				data, err := os.ReadFile(path + ".before-request")
				if err != nil || !strings.Contains(string(data), `"NotificationReady":true`) ||
					strings.Contains(string(data), `"NotificationStarted":true`) {
					t.Fatalf("rollback=%s error=%v", data, err)
				}
			}
			syncFailed = true
			return syncErr
		}
		return syncJournalDirectory(dir)
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, syncErr) || restoreFails && !errors.Is(err, restoreErr) || len(out.messages) != 0 {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	if restoreFails {
		persisted, err := readCandidateState(path)
		_, backupErr := os.Stat(path + ".before-request")
		if err != nil || backupErr != nil || !persisted.Pending[hit.ASIN].NotificationStarted {
			t.Fatalf("persisted=%+v error=%v backup error=%v", persisted, err, backupErr)
		}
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
	for _, name := range []string{"sync", "sync and restore"} {
		t.Run(name, func(t *testing.T) { testCandidateBeforePutFailure(t, name == "sync and restore") })
	}
}

func testCandidateBeforePutFailure(t *testing.T, restoreFails bool) {
	t.Helper()
	store, keys := checkFixtures()
	unversioned := etagOnlyStore{ObjectStore: store}
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	putCalled := false
	first, out := testRunner(&storeBeforePut{ObjectStore: unversioned, key: keys.Upcoming, run: func() { putCalled = true }},
		keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("directory sync failed")
	restoreErr := errors.New("restore rename failed")
	syncFailed := false
	first.journal.rename = func(from, to string) error {
		if restoreFails && syncFailed && to == path {
			return restoreErr
		}
		return os.Rename(from, to)
	}
	first.journal.syncDir = func(dir string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), `"UpcomingRevision":"etag:`) {
			syncFailed = true
			return syncErr
		}
		return syncJournalDirectory(dir)
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, syncErr) || restoreFails && !errors.Is(err, restoreErr) ||
		putCalled || len(out.messages) != 0 ||
		mustObject(t, store, keys.Upcoming) != "[]" {
		t.Fatalf("first run error=%v notifications=%v", err, out.messages)
	}
	if restoreFails {
		persisted, err := readCandidateState(path)
		_, backupErr := os.Stat(path + ".before-request")
		if err != nil || backupErr != nil || persisted.Pending[hit.ASIN].UpcomingRevision == "" {
			t.Fatalf("persisted=%+v error=%v backup error=%v", persisted, err, backupErr)
		}
	}
	restarted, out := testRunner(unversioned, keys, confirmedHitCatalog(hit))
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
	pending := candidateWork{Kind: NewRelease, Author: hit.Authors[0], NotificationReady: true}
	pending.Kindle.Book.ASIN = hit.ASIN
	if err := runner.savePending(pending); err != nil {
		t.Fatal(err)
	}
	pending.NotificationStarted = true
	if err := runner.journal.updateBeforeRequest(t.Context(), pending.save); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if len(out.messages) != 0 || !runner.journal.state.Seen[hit.ASIN] || len(runner.journal.state.Pending) != 0 {
		t.Fatalf("notifications=%v state=%+v", out.messages, runner.journal.state)
	}
}

func TestUnsentCandidateSurvivesRequestMarkerAndRestoreFailure(t *testing.T) {
	for _, operation := range []string{"upcoming PUT", "notification"} {
		t.Run(operation, func(t *testing.T) {
			store, keys := checkFixtures()
			hit := sampleKindleHit()
			path := filepath.Join(t.TempDir(), "candidates.json")
			putCalled := false
			wrapper := &storeBeforePut{ObjectStore: store, key: keys.Upcoming, run: func() { putCalled = true }}
			first, out := testRunner(wrapper, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
			first.journal = NewCandidateJournal(path)
			armErr := syscall.EFBIG
			restoreErr := errors.New("restore rename failed")
			armFailed := false
			first.journal.syncRequest = func(file *os.File) error {
				if armFailed {
					t.Fatal("unexpected attempt to append a cancellation marker")
				}
				state, err := readCandidateState(path)
				if err != nil {
					return err
				}
				pending := state.Pending[hit.ASIN]
				if pending.UpcomingRevision == "" && !pending.NotificationStarted {
					return file.Sync()
				}
				started := pending.NotificationStarted
				if !armFailed && started == (operation == "notification") {
					armFailed = true
					if err := file.Close(); err != nil {
						return err
					}
					return armErr
				}
				return file.Sync()
			}
			first.journal.rename = func(from, to string) error {
				if armFailed && to == path {
					return restoreErr
				}
				return os.Rename(from, to)
			}
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, armErr) || !errors.Is(err, restoreErr) ||
				len(out.messages) != 0 || putCalled != (operation == "notification") {
				t.Fatalf("first error=%v PUT=%v messages=%v", err, putCalled, out.messages)
			}
			backup, err := os.ReadFile(path + ".before-request")
			if err != nil || strings.Contains(string(backup), requestArmed) {
				t.Fatalf("unarmed recovery snapshot=%q error=%v", backup, err)
			}
			restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
			restarted.journal = NewCandidateJournal(path)
			for range 2 {
				if err := restarted.Run(t.Context(), NewRelease); err != nil {
					t.Fatal(err)
				}
			}
			if len(out.messages) != 1 || !strings.Contains(mustObject(t, store, keys.Upcoming), hit.ASIN) {
				t.Fatalf("notifications=%v", out.messages)
			}
		})
	}
}

func TestPublishedRequestMarkerPreservesUnsentSnapshotOnRestoreFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "candidates.json")
	journal := NewCandidateJournal(path)
	if err := journal.update(func(state *candidateState) { state.Seen["existing"] = true }); err != nil {
		t.Fatal(err)
	}
	syncErr := errors.New("sync published marker")
	restoreErr := errors.New("restore rename")
	failed := false
	journal.syncDir = func(dir string) error {
		data, _ := os.ReadFile(path + ".before-request")
		if strings.HasSuffix(string(data), requestArmed) {
			failed = true
			return syncErr
		}
		return syncJournalDirectory(dir)
	}
	journal.rename = func(from, to string) error {
		if failed && to == path {
			return restoreErr
		}
		return os.Rename(from, to)
	}
	err := journal.updateBeforeRequest(t.Context(), func(state *candidateState) { state.Seen["request"] = true })
	if !errors.Is(err, syncErr) || !errors.Is(err, restoreErr) {
		t.Fatalf("request preparation error=%v", err)
	}
	if _, err := os.Stat(path + ".request-unsent"); err != nil {
		t.Fatal(err)
	}
	restarted := NewCandidateJournal(path)
	if err := restarted.load(); err != nil || !restarted.state.Seen["existing"] || restarted.state.Seen["request"] {
		t.Fatalf("restored state=%+v error=%v", restarted.state, err)
	}
}

func TestUnsentRequestRecoveryUsesTheSameMarkerGeneration(t *testing.T) {
	for _, mode := range []string{"replace marker", "retry same request", "preserve another request"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "candidates.json")
			first := NewCandidateJournal(path)
			if err := first.update(func(state *candidateState) { state.Seen["baseline"] = true }); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			published := false
			first.syncDir = func(dir string) error {
				if data, _ := os.ReadFile(path + ".before-request"); strings.HasSuffix(string(data), requestArmed) {
					published = true
					cancel()
				}
				return syncJournalDirectory(dir)
			}
			writeErr := errors.New("journal write unavailable")
			first.rename = func(from, to string) error {
				if published && (to == path || to == path+".request-unsent") {
					return writeErr
				}
				return os.Rename(from, to)
			}
			if mode != "replace marker" {
				first.cancelMarker = func(string, int64) error { return writeErr }
			}
			err := first.updateBeforeRequest(ctx, func(state *candidateState) { state.Seen["first request"] = true })
			if !errors.Is(err, context.Canceled) || !errors.Is(err, writeErr) {
				t.Fatalf("prepare request error=%v", err)
			}
			backup, err := os.ReadFile(path + ".before-request")
			if err != nil || strings.HasSuffix(string(backup), requestAborted) != (mode == "replace marker") {
				t.Fatalf("recovery snapshot=%q error=%v", backup, err)
			}
			first.rename = os.Rename
			first.syncDir = syncJournalDirectory
			first.cancelMarker = first.cancelRequestMarker
			restarted := first
			if mode != "retry same request" {
				restarted = NewCandidateJournal(path)
			}
			if err := restarted.load(); err != nil {
				t.Fatal(err)
			}
			if mode == "preserve another request" {
				if !restarted.state.Seen["first request"] {
					t.Fatal("a new runner cannot establish the result when no cancellation was persisted")
				}
				if err := restarted.updateBeforeRequest(t.Context(), func(state *candidateState) { state.Seen["second request"] = true }); err != nil {
					t.Fatal(err)
				}
				if err := first.load(); err != nil || !first.state.Seen["second request"] {
					t.Fatalf("another runner's armed request was rolled back: state=%+v error=%v", first.state, err)
				}
			} else if restarted.state.Seen["first request"] || !restarted.state.Seen["baseline"] {
				t.Fatalf("unsent request was not rolled back: state=%+v", restarted.state)
			}
		})
	}
}

func TestCancellationDuringNotificationJournalWriteLeavesCandidatePending(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(store, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first.journal.syncRequest = func(file *os.File) error {
		state, err := readCandidateState(path)
		if err != nil {
			return err
		}
		if state.Pending[hit.ASIN].NotificationStarted {
			cancel()
		}
		return file.Sync()
	}
	if err := first.Run(ctx, NewRelease); !errors.Is(err, context.Canceled) || len(out.messages) != 0 {
		t.Fatalf("first error=%v notifications=%v", err, out.messages)
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.journal.load(); err != nil {
		t.Fatal(err)
	}
	if pending := restarted.journal.state.Pending[hit.ASIN]; !pending.NotificationReady || pending.NotificationStarted ||
		restarted.journal.state.Seen[hit.ASIN] {
		t.Fatalf("state=%+v", restarted.journal.state)
	}
	for range 2 {
		if err := restarted.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
	}
	if len(out.messages) != 1 {
		t.Fatalf("notifications=%v", out.messages)
	}
}

type failSecondAuthorPut struct {
	storage.ObjectStore
	key    string
	count  int
	cancel context.CancelFunc
}

func (s *failSecondAuthorPut) Put(ctx context.Context, key string, body []byte, opts storage.PutOptions) error {
	if key == s.key {
		s.count++
		if s.count == 2 {
			s.cancel()
			return storage.ErrWriteRejected
		}
	}
	return s.ObjectStore.Put(ctx, key, body, opts)
}

func TestCandidateResumesLatestReleaseUpdatesForCoauthors(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者A", "作者B"}
	path := filepath.Join(t.TempDir(), "candidates.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failing := &failSecondAuthorPut{ObjectStore: store, key: keys.Authors, cancel: cancel}
	first, firstOut := testRunner(failing, keys,
		testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(ctx, NewRelease); err == nil || len(firstOut.messages) != 0 {
		t.Fatalf("first run error=%v notifications=%v", err, firstOut.messages)
	}
	initial, err := first.authors.Authors(t.Context())
	if err != nil || len(initial) != 2 || initial[0].Name != "作者A" || !strings.Contains(initial[0].LatestReleaseURL, hit.ASIN) ||
		initial[1].Name != "作者B" || !initial[1].LatestReleaseDate.IsZero() {
		t.Fatalf("authors before restart=%+v error=%v", initial, err)
	}
	onDisk := NewCandidateJournal(path)
	if err := onDisk.load(); err != nil {
		t.Fatal(err)
	}
	if pending := onDisk.state.Pending[hit.ASIN]; pending.Author != "作者A" || !slices.Equal(pending.Coauthors, []string{"作者B"}) {
		t.Fatalf("stored candidate=%+v", pending)
	}
	restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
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
		{"paper detail overrides stale card", "2026-12-18", false},
		{"earlier release with new title", "2026-12-15", false},
		{"notification already started", "2026-12-18", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testPendingPaperAuthorUpdate(t, tc.newDate, tc.started) })
	}
}

func TestProductReleaseOnlyUpdatesConfirmedContributors(t *testing.T) {
	for _, confirmed := range [][]string{{"作者B"}, {"作者A", "作者B"}} {
		t.Run(strings.Join(confirmed, "+"), func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
			runner, _ := testRunner(store, keys, testCatalog{})
			hit := sampleKindleHit()
			product := amazon.Product{Edition: hit.Edition, Title: "商品詳細の題名", Authors: confirmed}
			date := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
			record := runner.bookRecord(product, date, book.NewPrice(773), runner.now())
			first := candidateWork{
				Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Author: "作者A",
				AuthorRelease: &candidateAuthorRelease{Date: date, Title: "検索カードの題名"},
			}
			if err := runner.savePending(first); err != nil {
				t.Fatal(err)
			}
			next := candidateWork{
				Kind: NewRelease, Kindle: first.Kindle, Author: "作者B",
				AuthorRelease: productAuthorRelease(record, confirmed, nil),
			}
			if err := runner.startCandidate(t.Context(), next, nil, false); err != nil {
				t.Fatal(err)
			}
			authors, err := runner.authors.Authors(t.Context())
			if err != nil || len(authors) != 2 {
				t.Fatalf("authors=%+v error=%v", authors, err)
			}
			for _, author := range authors {
				want := ""
				if slices.Contains(confirmed, author.Name) {
					want = product.Title
				}
				if author.LatestReleaseTitle != want {
					t.Fatalf("author=%+v expected title=%q", author, want)
				}
			}
		})
	}
}

func TestLegacyPaperCandidateConfirmsAuthorsBeforeUpdating(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	product := amazon.Product{
		Edition: hit.Edition, Title: "確認した題名", ReleaseDate: "2026-12-18", Authors: []string{"作者B"},
	}
	path := filepath.Join(t.TempDir(), "candidates.json")
	runner, _ := testRunner(store, keys, testCatalog{})
	runner.journal = NewCandidateJournal(path)
	record := runner.bookRecord(product, time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), book.NewPrice(773), runner.now())
	pending := candidateWork{Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Author: "作者A", Coauthors: []string{"作者B"}}
	if err := runner.savePending(pending); err != nil {
		t.Fatal(err)
	}
	resumed, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{hit.ASIN: product}})
	resumed.journal = NewCandidateJournal(path)
	if err := resumed.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	authors, err := resumed.authors.Authors(t.Context())
	if err != nil || len(authors) != 2 || authors[0].Name != "作者B" || authors[0].LatestReleaseTitle != product.Title ||
		authors[0].LatestReleaseDate.Format(time.DateOnly) != product.ReleaseDate || !authors[1].LatestReleaseDate.IsZero() ||
		len(out.messages) != 0 {
		t.Fatalf("authors=%+v error=%v notifications=%v", authors, err, out.messages)
	}
}

func TestSavedLegacyPaperCandidateNotifiesBeforeAuthorVerification(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
	hit := sampleKindleHit()
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, out := testRunner(store, keys, testCatalog{})
	first.journal = NewCandidateJournal(path)
	source, exists, err := first.paper.Record(t.Context(), paperASIN)
	if err != nil || !exists {
		t.Fatalf("paper exists=%v error=%v", exists, err)
	}
	product := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate}
	record := first.bookRecord(product, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), book.NewPrice(773), first.now())
	for _, key := range []string{keys.Upcoming, keys.Notified} {
		if _, err := storage.NewBookFileStore(store, key).InsertIfMissing(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	pending := candidateWork{
		Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, Paper: &source, Author: hit.Authors[0],
		UpcomingSaved: true, NotificationReady: true,
	}
	if err := first.savePending(pending); err != nil {
		t.Fatal(err)
	}
	if err := first.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 1 {
		t.Fatalf("paper error=%v notifications=%v", err, out.messages)
	}
	if _, ok := first.journal.state.AuthorUpdates[hit.ASIN]; !ok {
		t.Fatal("author update was not retained")
	}
	product.Authors = hit.Authors
	resumed, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{hit.ASIN: product}})
	resumed.journal = NewCandidateJournal(path)
	if err := resumed.Run(t.Context(), NewRelease); err != nil || !strings.Contains(mustObject(t, store, keys.Authors), hit.ASIN) ||
		len(resumed.journal.state.AuthorUpdates) != 0 || len(out.messages) != 0 {
		t.Fatalf("author update error=%v queued=%v notifications=%v", err, resumed.journal.state.AuthorUpdates, out.messages)
	}
}

func TestConfirmedPaperAuthorUsesCurrentSearchPrice(t *testing.T) {
	for _, tc := range []struct {
		paperPrice, searchPrice int
		editionLink             bool
		wantUpdate              bool
	}{
		{200, 773, false, true},
		{773, 200, false, false},
		{773, 200, true, true},
	} {
		store, keys := checkFixtures()
		hit := sampleKindleHit()
		hit.PriceYen = &tc.searchPrice
		catalog := testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}}
		productPrice := 773
		product := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, Authors: hit.Authors, PriceYen: &productPrice}
		if tc.editionLink {
			catalog.hits["books"] = []amazon.SearchHit{{Edition: hit.Edition, LinkedEdition: true}}
			catalog.products = map[string]amazon.Product{hit.ASIN: product}
		}
		runner, out := testRunner(store, keys, catalog)
		record := runner.bookRecord(product, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), book.NewPrice(float64(tc.paperPrice)), runner.now())
		if err := runner.savePending(candidateWork{
			Kind: PaperToKindle, Kindle: storage.BookRecord{Book: record}, AuthorRelease: productAuthorRelease(record, hit.Authors, nil),
		}); err != nil {
			t.Fatal(err)
		}
		if err := runner.Run(t.Context(), NewRelease); err != nil ||
			strings.Contains(mustObject(t, store, keys.Authors), hit.ASIN) != tc.wantUpdate || len(out.messages) != 0 {
			t.Fatalf("paper price=%d search price=%d error=%v notifications=%v", tc.paperPrice, tc.searchPrice, err, out.messages)
		}
	}
}

func TestNewReleaseChecksLinkedEditionAfterLowProductPrice(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	hit.PriceYen = nil
	catalog := testCatalog{
		hits: map[string][]amazon.SearchHit{
			"kindle": {hit},
			"books":  {{Edition: hit.Edition, LinkedEdition: true}},
		},
		products: make(map[string]amazon.Product),
	}
	runner, out := testRunner(store, keys, catalog)
	calls := 0
	runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) {
		price := 200
		if calls > 0 {
			price = 773
		}
		calls++
		catalog.products[asin] = amazon.Product{
			Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, Authors: hit.Authors, PriceYen: &price,
		}
	}}
	if err := runner.Run(t.Context(), NewRelease); err != nil || calls != 2 || len(out.messages) != 1 {
		t.Fatalf("run error=%v detail requests=%d notifications=%v", err, calls, out.messages)
	}
}

func TestRevalidatedNewReleaseUsesFreshDateWithoutReplacingSavedBook(t *testing.T) {
	for _, tc := range []struct {
		date, title, saved string
		price              int
		wantNotice         bool
	}{
		{"2026-12-10", "確認した題名", "[]", 925, false},
		{"2026-12-22", "確認した題名", "[]", 925, true},
		{"2026-12-22", "確認した題名", `[{"ASIN":"B0HN1P7RV5","Title":"手動編集","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"keep"}]`, 925, false},
		{"2026-12-22", "除外対象の題名", "[]", 925, false},
		{"2026-12-22", "確認した題名", "[]", 100, false},
	} {
		store, keys := checkFixtures()
		store.Seed(keys.Upcoming, tc.saved)
		hit := sampleKindleHit()
		product := amazon.Product{Edition: hit.Edition, Title: tc.title, ReleaseDate: tc.date, Authors: hit.Authors, PriceYen: &tc.price}
		runner, out := testRunner(store, keys, testCatalog{
			products: map[string]amazon.Product{hit.ASIN: product},
			hits:     map[string][]amazon.SearchHit{"kindle": {hit}},
		})
		runner.keywords = []string{"除外対象"}
		oldDate := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
		oldBook := runner.bookRecord(amazon.Product{Edition: hit.Edition, Title: "以前の題名"}, oldDate, book.NewPrice(773), runner.now())
		pending := candidateWork{
			Kind: NewRelease, Kindle: storage.BookRecord{Book: oldBook}, Author: hit.Authors[0],
			AuthorRelease: productAuthorRelease(oldBook, nil, nil), Notify: true,
		}
		if err := runner.savePending(pending); err != nil {
			t.Fatal(err)
		}
		if err := runner.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
		upcoming := mustObject(t, store, keys.Upcoming)
		if tc.wantNotice {
			if len(out.messages) != 1 || !strings.Contains(out.messages[0], tc.date) || !strings.Contains(upcoming, tc.date) ||
				!strings.Contains(upcoming, `"CurrentPrice": 925`) || !strings.Contains(upcoming, `"MaxPrice": 925`) {
				t.Fatalf("upcoming=%s notifications=%v", upcoming, out.messages)
			}
		} else if upcoming != tc.saved || len(out.messages) != 0 {
			t.Fatalf("upcoming=%s notifications=%v", upcoming, out.messages)
		}
	}
}

func TestRetriedNewReleaseCorrectsOnlyPreviouslyWrittenAuthorValue(t *testing.T) {
	for _, mode := range []string{"earlier release", "new title only", "manual title", "different ASIN", "previous newer work", "duplicate author",
		"merged authors", "merged manual row", "journal write failure", "verified first"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			hit := sampleKindleHit()
			hit.ReleaseDate = "2026-12-25"
			switch mode {
			case "previous newer work":
				store.Seed(keys.Authors, `[{"Name":"篠浦知螺","LatestReleaseDate":"2026-12-20","LatestReleaseTitle":"元の最新作",
					"LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HH8R286V","Custom":"keep"}]`)
			case "duplicate author":
				store.Seed(keys.Authors, `[
					{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Custom":"keep"},
					{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Custom":"manual",
					 "LatestReleaseDate":"2026-12-25T00:00:00Z","LatestReleaseTitle":"新刊",
					 "LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5"}
				]`)
			case "merged authors":
				store.Seed(keys.Authors, `[
					{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Custom":"keep"},
					{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Memo":"keep too"}
				]`)
			case "merged manual row":
				store.Seed(keys.Authors, `[
					{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Custom":"keep"},
					{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Memo":"manual",
					 "LatestReleaseDate":"2026-12-25T00:00:00Z","LatestReleaseTitle":"新刊",
					 "LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5"}
				]`)
			}
			path := filepath.Join(t.TempDir(), "candidates.json")
			var firstStore storage.ObjectStore = rejectUpcomingStore{ObjectStore: store}
			written := false
			failure := errors.New("journal write after author S3 PUT")
			if mode == "journal write failure" {
				firstStore = &storeBeforePut{ObjectStore: firstStore, key: keys.Authors, run: func() { written = true }}
			}
			firstCatalog := testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}}
			if mode == "verified first" {
				firstCatalog = confirmedHitCatalog(hit)
				firstCatalog.hits = map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}}
			}
			first, out := testRunner(firstStore, keys, firstCatalog)
			first.journal = NewCandidateJournal(path)
			wantFailure := error(storage.ErrWriteRejected)
			if mode == "journal write failure" {
				wantFailure = failure
				first.journal.rename = func(from, to string) error {
					if written && to == path {
						return failure
					}
					return os.Rename(from, to)
				}
			}
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, wantFailure) || len(out.messages) != 0 {
				t.Fatalf("initial error=%v notifications=%v", err, out.messages)
			}
			authorBefore := mustObject(t, store, keys.Authors)
			if !strings.Contains(authorBefore, hit.Title) || !strings.Contains(authorBefore, hit.ReleaseDate) {
				t.Fatalf("first author update=%s", authorBefore)
			}
			newDate := "2026-12-18"
			switch mode {
			case "new title only":
				newDate = hit.ReleaseDate
			case "manual title":
				newDate = "2026-12-26"
				authorBefore = strings.Replace(authorBefore, hit.Title, "手動変更", 1)
				store.Seed(keys.Authors, authorBefore)
			case "different ASIN":
				authorBefore = strings.ReplaceAll(authorBefore, hit.ASIN, "B0HH8R286V")
				store.Seed(keys.Authors, authorBefore)
			}
			const corrected = "商品詳細で確認した題名"
			price := 925
			product := amazon.Product{Edition: hit.Edition, Title: corrected, ReleaseDate: newDate, Authors: hit.Authors, PriceYen: &price}
			recovered := mode == "new title only" || mode == "manual title" || mode == "verified first"
			var secondStore storage.ObjectStore = rejectUpcomingStore{ObjectStore: store}
			if recovered {
				secondStore = store
			}
			second, out := testRunner(secondStore, keys, testCatalog{
				hits:     map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}},
				products: map[string]amazon.Product{hit.ASIN: product},
			})
			second.journal = NewCandidateJournal(path)
			if err := second.Run(t.Context(), NewRelease); recovered && (err != nil || len(out.messages) != 1) ||
				!recovered && (!errors.Is(err, storage.ErrWriteRejected) || len(out.messages) != 0) {
				t.Fatalf("second error=%v notifications=%v", err, out.messages)
			}
			notices := slices.Clone(out.messages)
			restarted, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{hit.ASIN: product}})
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			notices = append(notices, out.messages...)
			for _, key := range []string{keys.Upcoming, keys.Notified} {
				if body := mustObject(t, store, key); !strings.Contains(body, corrected) ||
					!strings.Contains(body, newDate) || !strings.Contains(body, `"CurrentPrice": 925`) {
					t.Fatalf("%s=%s", key, body)
				}
			}
			if len(notices) != 1 || !strings.Contains(notices[0], newDate) || !strings.Contains(notices[0], corrected) {
				t.Fatalf("notifications=%v", notices)
			}
			got := mustObject(t, store, keys.Authors)
			if mode == "manual title" || mode == "different ASIN" {
				if got != authorBefore {
					t.Fatalf("author edit was overwritten: %s", got)
				}
			} else if mode == "previous newer work" {
				if !strings.Contains(got, "元の最新作") || !strings.Contains(got, "2026-12-20") ||
					!strings.Contains(got, "B0HH8R286V") || strings.Contains(got, hit.ASIN) {
					t.Fatalf("newer previous work was lost: %s", got)
				}
			} else if !strings.Contains(got, corrected) || !strings.Contains(got, newDate) || !strings.Contains(got, `"Custom": "keep"`) {
				t.Fatalf("author correction=%s", got)
			}
			if mode == "merged authors" {
				authors, err := storage.DecodeAuthors([]byte(got))
				if err != nil || len(authors) != 1 || string(authors[0].Extra["Memo"]) != `"keep too"` ||
					authors[0].Author.LatestReleaseTitle != corrected {
					t.Fatalf("merged author was not corrected: %s error=%v", got, err)
				}
			}
			if mode == "duplicate author" || mode == "merged manual row" {
				authors, err := storage.DecodeAuthors([]byte(got))
				if err != nil || len(authors) != 2 {
					t.Fatalf("authors=%s error=%v", got, err)
				}
				for _, author := range authors {
					if (string(author.Extra["Custom"]) == `"manual"` || string(author.Extra["Memo"]) == `"manual"`) &&
						author.Author.LatestReleaseTitle != hit.Title {
						t.Fatalf("other author row changed: %s", got)
					}
				}
			}
		})
	}
}

func TestResumedNewReleaseUpdatesCoauthorsWithoutRenotifying(t *testing.T) {
	for _, mode := range []string{"unsaved", "notification ready, owner search", "notification ready, coauthor search"} {
		ready := mode != "unsaved"
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
			hit := sampleKindleHit()
			hit.Authors = []string{"作者A"}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys,
				testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {hit}}}})
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatalf("initial error=%v", err)
			}
			pending := first.journal.state.Pending[hit.ASIN]
			if pending.Author != "作者A" || len(pending.Coauthors) != 0 {
				t.Fatalf("initial candidate=%+v", pending)
			}
			if ready {
				pending.UpcomingSaved, pending.NotificationReady = true, true
				pending.AuthorRelease = productAuthorRelease(pending.Kindle.Book, hit.Authors, hit.PriceYen)
				for _, key := range []string{keys.Upcoming, keys.Notified} {
					if _, err := storage.NewBookFileStore(store, key).InsertIfMissing(t.Context(), pending.Kindle.Book); err != nil {
						t.Fatal(err)
					}
				}
				if err := first.savePending(pending); err != nil {
					t.Fatal(err)
				}
			}
			hit.Authors = []string{"作者A", "作者B"}
			catalog := confirmedHitCatalog(hit)
			searchAuthor := "作者B"
			if mode == "notification ready, owner search" {
				searchAuthor = "作者A"
			}
			catalog.authorHits = map[string]map[string][]amazon.SearchHit{searchAuthor: {"kindle": {hit}}}
			restarted, out := testRunner(store, keys, catalog)
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			authors, err := restarted.authors.Authors(t.Context())
			if err != nil || len(authors) != 2 || len(out.messages) != 1 {
				t.Fatalf("authors=%+v error=%v notifications=%v", authors, err, out.messages)
			}
			for _, author := range authors {
				if !strings.Contains(author.LatestReleaseURL, hit.ASIN) {
					t.Fatalf("author not updated: %+v", author)
				}
			}
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
				t.Fatalf("repeat error=%v notifications=%v", err, out.messages)
			}
		})
	}
}

func TestRejectedContributorRestoresOnlyUnchangedAuthorRows(t *testing.T) {
	for _, mode := range []string{"owned", "manual edit", "different release"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[
				{"Name":"作者A","LatestReleaseDate":"2026-12-01","LatestReleaseTitle":"一冊目","Memo":"first"},
				{"Name":"作者A","LatestReleaseDate":"2026-12-02","LatestReleaseTitle":"二冊目","Custom":"second"},
				{"Name":"作者B"}
			]`)
			stale := sampleKindleHit()
			stale.Authors = []string{"作者A"}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys,
				testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {stale}}}})
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatalf("initial error=%v", err)
			}
			updated := mustObject(t, store, keys.Authors)
			rows, err := storage.DecodeAuthors([]byte(updated))
			if err != nil || len(rows) != 2 || !strings.Contains(updated, stale.ASIN) {
				t.Fatalf("initial authors=%s error=%v", updated, err)
			}
			switch mode {
			case "manual edit":
				store.Seed(keys.Authors, strings.Replace(updated, stale.Title, "手動題名", 1))
			case "different release":
				store.Seed(keys.Authors, strings.ReplaceAll(updated, stale.ASIN, "B0HH8R286V"))
			}
			verified := stale
			verified.Authors = []string{"作者B"}
			catalog := confirmedHitCatalog(verified)
			catalog.authorHits = map[string]map[string][]amazon.SearchHit{
				"作者A": {"kindle": {stale}}, "作者B": {"kindle": {verified}},
			}
			restarted, out := testRunner(store, keys, catalog)
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 ||
				!strings.Contains(out.messages[0], "作者B") {
				t.Fatalf("retry error=%v notifications=%v", err, out.messages)
			}
			restarted, nextOut := testRunner(store, keys, catalog)
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(nextOut.messages) != 0 {
				t.Fatalf("stale card retry error=%v notifications=%v", err, nextOut.messages)
			}
			rows, err = storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if err != nil {
				t.Fatal(err)
			}
			var titles []string
			for _, row := range rows {
				if row.Author.Name == "作者A" {
					titles = append(titles, row.Author.LatestReleaseTitle)
					if mode == "different release" && !strings.Contains(row.Author.LatestReleaseURL, "B0HH8R286V") {
						t.Fatalf("unrelated release was reverted: %+v", row)
					}
				}
			}
			want := []string{"二冊目", "一冊目"}
			switch mode {
			case "manual edit":
				want = []string{"手動題名"}
			case "different release":
				want = []string{stale.Title}
			}
			if !slices.Equal(titles, want) {
				t.Fatalf("author A titles=%v want=%v", titles, want)
			}
			if body := mustObject(t, store, keys.Authors); !strings.Contains(body, `"Memo": "first"`) ||
				!strings.Contains(body, `"Custom": "second"`) {
				t.Fatalf("unknown fields lost: %s", body)
			}
		})
	}
}

func TestRejectedSearchContributorRequiresProductWithoutPendingCandidate(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者 A"}]`)
	stale := sampleKindleHit()
	stale.Authors = []string{"作者 A"}
	verified := stale
	verified.Authors = []string{"作者B"}
	path := filepath.Join(t.TempDir(), "candidates.json")
	catalog := confirmedHitCatalog(verified)
	catalog.authorHits = map[string]map[string][]amazon.SearchHit{
		"作者 A": {"books": {{Edition: stale.Edition, LinkedEdition: true}}},
	}
	runner, out := testRunner(store, keys, catalog)
	runner.journal = NewCandidateJournal(path)
	if err := runner.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 || len(runner.journal.state.Pending) != 0 {
		t.Fatalf("first error=%v notifications=%v", err, out.messages)
	}
	store.Seed(keys.Authors, `[{"Name":"作者A"}]`)
	catalog.authorHits = map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {stale}}}
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	var lookups []string
	restarted.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) { lookups = append(lookups, id) }}
	if err := restarted.Run(t.Context(), NewRelease); err != nil || !slices.Equal(lookups, []string{stale.ASIN}) ||
		len(out.messages) != 0 || mustObject(t, store, keys.Upcoming) != "[]" ||
		strings.Contains(mustObject(t, store, keys.Authors), stale.ASIN) {
		t.Fatalf("repeat error=%v lookups=%v notifications=%v", err, lookups, out.messages)
	}
}

func TestRejectedAuthorWriteDoesNotClaimAnotherWritersUpdate(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者A"}
	date, err := time.Parse(time.DateOnly, hit.ReleaseDate)
	if err != nil {
		t.Fatal(err)
	}
	writer := storage.NewAuthorFileStore(store, keys.Authors)
	conflict := &storeBeforePut{ObjectStore: rejectUpcomingStore{ObjectStore: store}, key: keys.Authors, run: func() {
		url := "https://www.amazon.co.jp/dp/" + hit.ASIN
		if changed, err := writer.UpdateLatestRelease(t.Context(), "作者A", date, hit.Title, url); err != nil || !changed {
			t.Fatalf("other writer changed=%v error=%v", changed, err)
		}
	}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(conflict, keys, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{
		"作者A": {"kindle": {hit}},
	}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatalf("first error=%v", err)
	}
	if history := first.journal.state.Pending[hit.ASIN].AuthorReleaseWrites["作者A"]; len(history) != 0 {
		t.Fatalf("rejected author attempt retained: %+v", history)
	}
	hit.Authors = []string{"作者B"}
	restarted, _ := testRunner(store, keys, confirmedHitCatalog(hit))
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"作者A", "作者B"} {
		authors, err := writer.Authors(t.Context())
		if err != nil || !slices.ContainsFunc(authors, func(author book.Author) bool {
			return author.Name == name && strings.Contains(author.LatestReleaseURL, hit.ASIN)
		}) {
			t.Fatalf("author %s not preserved: %+v error=%v", name, authors, err)
		}
	}
}

func TestAuthorHistoryRequiresAcknowledgedPutAcrossRestart(t *testing.T) {
	for _, mode := range []string{"prepare directory sync", "rejected put rollback", "lost response"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
			hit := sampleKindleHit()
			hit.Authors = []string{"作者A"}
			date, err := time.Parse(time.DateOnly, hit.ReleaseDate)
			if err != nil {
				t.Fatal(err)
			}
			writer := storage.NewAuthorFileStore(store, keys.Authors)
			otherWrite := func() {
				changed, err := writer.UpdateLatestRelease(t.Context(), "作者A", date, hit.Title, "https://www.amazon.co.jp/dp/"+hit.ASIN)
				if err != nil || !changed {
					t.Fatalf("other writer changed=%v error=%v", changed, err)
				}
			}
			path := filepath.Join(t.TempDir(), "candidates.json")
			pathFailure := errors.New("journal unavailable")
			putCalled := false
			var firstStore storage.ObjectStore = store
			if mode == "lost response" {
				firstStore = &storeLosingPutResponse{ObjectStore: store, key: keys.Authors}
			}
			firstStore = &storeBeforePut{ObjectStore: firstStore, key: keys.Authors, run: func() {
				putCalled = true
				if mode == "rejected put rollback" {
					otherWrite()
				}
			}}
			first, out := testRunner(firstStore, keys, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{
				"作者A": {"kindle": {hit}},
			}})
			first.journal = NewCandidateJournal(path)
			failRestore := false
			if mode == "prepare directory sync" {
				first.journal.syncDir = func(dir string) error {
					state, err := readCandidateState(path)
					if err == nil && len(state.Pending[hit.ASIN].AuthorReleaseWrites["作者A"]) > 0 {
						failRestore = true
						return pathFailure
					}
					return syncJournalDirectory(dir)
				}
			}
			first.journal.rename = func(from, to string) error {
				if to == path && (failRestore || mode == "rejected put rollback" && putCalled) {
					return pathFailure
				}
				return os.Rename(from, to)
			}
			err = first.Run(t.Context(), NewRelease)
			if err == nil || len(out.messages) != 0 || putCalled != (mode != "prepare directory sync") ||
				mode != "lost response" && !errors.Is(err, pathFailure) {
				t.Fatalf("first error=%v PUT=%v notifications=%v", err, putCalled, out.messages)
			}
			if mode == "prepare directory sync" {
				otherWrite()
			}
			hit.Authors = []string{"作者B"}
			restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
				t.Fatalf("restart error=%v notifications=%v", err, out.messages)
			}
			authors, err := writer.Authors(t.Context())
			if err != nil || !slices.ContainsFunc(authors, func(author book.Author) bool {
				return author.Name == "作者A" && strings.Contains(author.LatestReleaseURL, hit.ASIN)
			}) {
				t.Fatalf("unowned update was reverted: %+v error=%v", authors, err)
			}
		})
	}
}

func TestAcknowledgedAuthorHistorySurvivesMarkerSyncErrorAndAnotherCandidate(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	firstHit, secondHit := sampleKindleHit(), sampleKindleHit()
	firstHit.Authors, firstHit.ReleaseDate = []string{"作者A"}, "2026-12-25"
	secondHit.Authors, secondHit.ASIN = []string{"作者B"}, "B0JN1P7RV5"
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, testCatalog{
		authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {firstHit}}, "作者B": {"kindle": {secondHit}}},
	})
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("author acknowledgement sync failed")
	failed := false
	first.journal.syncRequest = func(file *os.File) error {
		if data, err := os.ReadFile(file.Name()); err == nil && strings.HasSuffix(string(data), authorRequestOwned) && !failed {
			active, err := os.ReadFile(path + ".before-request")
			if err != nil || !strings.HasSuffix(string(active), authorRequestArmed) {
				t.Fatalf("first acknowledgment attempt modified active marker: %q, %v", active, err)
			}
			failed = true
			return syncErr
		}
		return file.Sync()
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, syncErr) ||
		len(first.journal.state.Pending[secondHit.ASIN].AuthorReleaseWrites["作者B"]) == 0 {
		t.Fatalf("first error=%v state=%+v", err, first.journal.state.Pending)
	}
	firstHit.ReleaseDate, firstHit.Title = "2026-12-18", "訂正後"
	catalog := confirmedHitCatalog(firstHit)
	catalog.products[secondHit.ASIN] = confirmedHitCatalog(secondHit).products[secondHit.ASIN]
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 2 {
		t.Fatalf("retry error=%v notifications=%v", err, out.messages)
	}
	authors, err := restarted.authors.Authors(t.Context())
	if err != nil || !slices.ContainsFunc(authors, func(author book.Author) bool {
		return author.Name == "作者A" && author.LatestReleaseTitle == firstHit.Title &&
			author.LatestReleaseDate.Format(time.DateOnly) == firstHit.ReleaseDate
	}) {
		t.Fatalf("acknowledged author was not corrected: %+v error=%v", authors, err)
	}
}

func TestAcknowledgedAuthorHistorySurvivesMarkerAndRecoveryFailures(t *testing.T) {
	for _, mode := range []string{"lost sync", "rename unavailable"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"作者A","LatestReleaseTitle":"元の最新作","LatestReleaseDate":"2026-12-01"},{"Name":"作者B"}]`)
			hit := sampleKindleHit()
			hit.Authors = []string{"作者A"}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, testCatalog{
				authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {hit}}},
			})
			first.journal = NewCandidateJournal(path)
			renameErr, syncErr := errors.New("replace author marker"), errors.New("interrupted after journal replacement")
			var failedReplacements int
			first.journal.rename = func(source, target string) error {
				if mode == "rename unavailable" && failedReplacements >= 2 {
					return syscall.EIO
				}
				if target == path+".before-request" {
					body, err := os.ReadFile(source)
					if err != nil {
						return err
					}
					if strings.HasSuffix(string(body), authorRequestOwned) {
						failedReplacements++
						return renameErr
					}
				}
				return os.Rename(source, target)
			}
			first.journal.syncDir = func(dir string) error {
				if state, err := readCandidateState(path); err == nil && state.AuthorAcknowledgement != "" && !strings.HasPrefix(state.AuthorAcknowledgement, "pending:") {
					return syncErr
				}
				return syncJournalDirectory(dir)
			}
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, renameErr) || mode == "lost sync" && !errors.Is(err, syncErr) || failedReplacements < 2 {
				t.Fatalf("first run did not exercise recovery: %v", err)
			}
			if mode == "lost sync" {
				if raw, err := os.ReadFile(path + ".before-request"); err != nil || !strings.HasSuffix(string(raw), authorRequestOwned) {
					t.Fatalf("original marker did not retain acknowledgement: %q, %v", raw, err)
				}
				raw, err := os.ReadFile(path + ".before-request")
				if err != nil {
					t.Fatal(err)
				}
				partial := append(raw[:len(raw)-len(authorRequestOwned)], authorRequestOwned[:9]+authorRequestArmed[9:]...)
				if err := os.WriteFile(path+".before-request", partial, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := NewCandidateJournal(path).load(); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recovery without acknowledgement state returned %v", err)
				}
				if err := os.Rename(path+".saved", path); err != nil {
					t.Fatal(err)
				}
			}
			hit.Authors = []string{"作者B"}
			restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 ||
				!strings.Contains(mustObject(t, store, keys.Authors), "元の最新作") {
				t.Fatalf("restart error=%v notifications=%v authors=%s", err, out.messages, mustObject(t, store, keys.Authors))
			}
		})
	}
}

func TestAcknowledgedAuthorSurvivesLossOfUnsyncedRenames(t *testing.T) {
	for _, readOnly := range []string{"", ".before-request"} {
		t.Run("read-only journal"+readOnly, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"}]`)
			path := filepath.Join(t.TempDir(), "candidates.json")
			h := sampleKindleHit()
			h.Authors = []string{"A"}
			var sent bool
			st := &storeBeforePut{ObjectStore: store, key: keys.Authors, run: func() {
				sent = true
				if err := os.Chmod(path+readOnly, 0400); err != nil {
					t.Fatal(err)
				}
				for _, p := range []string{path, path + ".before-request"} {
					if err := os.Link(p, p+".durable"); err != nil {
						t.Fatal(err)
					}
				}
			}}
			first, _ := testRunner(st, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {h}}})
			first.journal = NewCandidateJournal(path)
			syncErr := errors.New("sync failed")
			first.journal.syncDir = func(dir string) error {
				if sent {
					return syncErr
				}
				return syncJournalDirectory(dir)
			}
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, syncErr) {
				t.Fatal(err)
			}
			for _, p := range []string{path, path + ".before-request"} {
				if err := os.Rename(p+".durable", p); err != nil {
					t.Fatal(err)
				}
			}
			h.Authors = []string{"B"}
			third, out := testRunner(store, keys, confirmedHitCatalog(h))
			third.journal = NewCandidateJournal(path)
			if err := third.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			got := mustObject(t, store, keys.Authors)
			if !strings.Contains(got, "Old") {
				t.Errorf("pending=%d notifications=%d authors=%s", len(third.journal.state.Pending), len(out.messages), got)
			}
		})
	}
}

type readFailureAfterConflict struct {
	storage.ObjectStore
	key              string
	conflict, failed bool
}

func (s *readFailureAfterConflict) Put(ctx context.Context, key string, body []byte, opts storage.PutOptions) error {
	err := s.ObjectStore.Put(ctx, key, body, opts)
	if key == s.key && errors.Is(err, storage.ErrPreconditionFailed) {
		s.conflict = true
	}
	return err
}

func (s *readFailureAfterConflict) Get(ctx context.Context, key string) (storage.Object, error) {
	if key == s.key && s.conflict && !s.failed {
		s.failed = true
		return storage.Object{}, context.DeadlineExceeded
	}
	return s.ObjectStore.Get(ctx, key)
}

type manualReuploadAfterRestore struct {
	*storage.MemStore
}

func (s manualReuploadAfterRestore) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if opts.RestoreID == "" {
		return s.MemStore.Put(ctx, key, data, opts)
	}
	before, err := s.Get(ctx, key)
	if err != nil {
		return err
	}
	if err := s.MemStore.Put(ctx, key, data, opts); err != nil {
		return err
	}
	s.Seed(key, strings.Replace(string(before.Body), `"Name": "C"`, `"Name": "C", "Memo":"edited"`, 1))
	return errors.New("lost")
}

func TestAuthorRestorePreservesManualReuploadWithOtherEdits(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(map[bool]string{false: "immediate", true: "after timeout"}[delayed], func(t *testing.T) {
			s, k := checkFixtures()
			s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"},{"Name":"C"}]`)
			path := filepath.Join(t.TempDir(), "file")
			h := sampleKindleHit()
			h.Authors = []string{"A"}
			r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {h}}})
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			h.Authors = []string{"B"}
			var target storage.ObjectStore = manualReuploadAfterRestore{s}
			pending := &delayedAuthorRestore{ObjectStore: s}
			if delayed {
				target = pending
			}
			r, _ = testRunner(target, k, confirmedHitCatalog(h))
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); err == nil {
				t.Fatal("expected lost")
			}

			target = s
			if delayed {
				target = &storeBeforePut{ObjectStore: s, key: k.Authors, run: func() {
					if pending.options.RestoreID == "" {
						t.Fatal("missing restore ID")
					}
					before := mustObject(t, s, k.Authors)
					if err := s.Put(t.Context(), k.Authors, pending.body, pending.options); err != nil {
						t.Fatal(err)
					}
					s.Seed(k.Authors, strings.Replace(before, `"Name": "C"`, `"Name": "C","Memo":"edited"`, 1))
				}}
			}
			r, _ = testRunner(target, k, confirmedHitCatalog(h))
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			if got := mustObject(t, s, k.Authors); !strings.Contains(got, h.ASIN) || !strings.Contains(got, "edited") || strings.Contains(got, "Old") {
				t.Error(got)
			}
		})
	}
}

func TestRejectedAuthorRestoreRetriesAfterUnrelatedConflict(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry", true: "restart"}[interrupt], func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"},{"Name":"C"}]`)
			path := filepath.Join(t.TempDir(), "candidates.json")
			h := sampleKindleHit()
			h.Authors = []string{"A"}
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {h}}})
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			h.Authors = []string{"B"}
			second, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Authors, cause: storage.ErrWriteRejected}, keys, confirmedHitCatalog(h))
			second.journal = NewCandidateJournal(path)
			if err := second.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			after := &storeAfterGet{ObjectStore: store, key: keys.Authors}
			conflict := &storeBeforePut{ObjectStore: after, key: keys.Authors, run: func() {
				body := mustObject(t, store, keys.Authors)
				b := strings.Replace(body, `"Name": "C"`, `"Name": "C","Memo":"changed"`, 1)
				if b == body {
					t.Fatal(body)
				}
				store.Seed(keys.Authors, b)
				after.run = func() {
					body := mustObject(t, store, keys.Authors)
					store.Seed(keys.Authors, strings.Replace(body, "changed", "changed twice", 1))
				}
			}}
			if interrupt {
				failed := &readFailureAfterConflict{ObjectStore: conflict, key: keys.Authors}
				retry, _ := testRunner(failed, keys, confirmedHitCatalog(h))
				retry.journal = NewCandidateJournal(path)
				if err := retry.Run(t.Context(), NewRelease); !errors.Is(err, context.DeadlineExceeded) || !failed.failed {
					t.Fatalf("expected a read failure after the conflict: %v", err)
				}
			}
			third, out := testRunner(conflict, keys, confirmedHitCatalog(h))
			third.journal = NewCandidateJournal(path)
			if err := third.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			got := mustObject(t, store, keys.Authors)
			if !strings.Contains(got, "Old") || !strings.Contains(got, "changed twice") {
				t.Errorf("pending=%d notifications=%d authors=%s", len(third.journal.state.Pending), len(out.messages), got)
			}
		})
	}
}

func TestAuthorRestoreRetryKeepsManualCopyAfterRestart(t *testing.T) {
	for _, mode := range []string{"successful restore", "lost restore response", "rejected restore", "reaffirmed between denials", "unapplied restore before reaffirmation", "corrected after unapplied restore"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[
				{"Name":"作者A","LatestReleaseTitle":"元の最新作","LatestReleaseDate":"2026-12-01","Memo":"keep"},
				{"Name":"作者B"}
			]`)
			hit := sampleKindleHit()
			hit.Authors = []string{"作者A"}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, testCatalog{
				authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {hit}}},
			})
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatalf("first error=%v", err)
			}
			rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if err != nil || len(rows) != 2 || rows[0].Author.Name != "作者A" || rows[0].Author.LatestReleaseTitle != hit.Title {
				t.Fatalf("after first run: %+v error=%v", rows, err)
			}
			body, err := storage.EncodeAuthors(append(rows, rows[0]))
			if err != nil {
				t.Fatal(err)
			}
			store.Seed(keys.Authors, string(body))
			hit.Authors = []string{"作者B"}
			var failing storage.ObjectStore = rejectUpcomingStore{ObjectStore: store}
			var rejectedRestore *failPutOnce
			var lostResponse *storeLosingPutResponse
			switch mode {
			case "lost restore response":
				lostResponse = &storeLosingPutResponse{ObjectStore: failing, key: keys.Authors}
				failing = lostResponse
			case "rejected restore":
				rejectedRestore = &failPutOnce{ObjectStore: failing, key: keys.Authors, cause: storage.ErrWriteRejected}
			case "unapplied restore before reaffirmation", "corrected after unapplied restore":
				rejectedRestore = &failPutOnce{ObjectStore: failing, key: keys.Authors, cause: errors.New("restore transport error")}
			}
			if rejectedRestore != nil {
				failing = rejectedRestore
			}
			attemptedRestore := false
			observed := &storeBeforePut{ObjectStore: failing, key: keys.Authors, when: func(body []byte) bool {
				proposed, err := storage.DecodeAuthors(body)
				if err != nil {
					t.Fatal(err)
				}
				var titles []string
				for _, row := range proposed {
					if row.Author.Name == "作者A" && string(row.Extra["Memo"]) == `"keep"` {
						titles = append(titles, row.Author.LatestReleaseTitle)
					}
				}
				attemptedRestore = slices.Equal(titles, []string{hit.Title, "元の最新作"})
				return true
			}, run: func() {}}
			second, out := testRunner(observed, keys, confirmedHitCatalog(hit))
			second.journal = NewCandidateJournal(path)
			if err := second.Run(t.Context(), NewRelease); err == nil || len(out.messages) != 0 {
				t.Fatalf("second error=%v notifications=%v", err, out.messages)
			}
			if !attemptedRestore || rejectedRestore != nil && !rejectedRestore.failed || lostResponse != nil && lostResponse.key != "" {
				t.Fatal("the first author write did not exercise the expected restore outcome")
			}
			if mode == "reaffirmed between denials" || mode == "unapplied restore before reaffirmation" || mode == "corrected after unapplied restore" {
				reaffirmed := hit
				reaffirmed.Authors = []string{"作者A"}
				if mode == "unapplied restore before reaffirmation" {
					reaffirmed.Authors = append(reaffirmed.Authors, "作者B")
				}
				if mode == "corrected after unapplied restore" {
					reaffirmed.Title, reaffirmed.ReleaseDate = "訂正後", "2026-12-21"
				}
				third, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, confirmedHitCatalog(reaffirmed))
				third.journal = NewCandidateJournal(path)
				if err := third.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
					t.Fatalf("reaffirmed run error=%v", err)
				}
				if mode == "corrected after unapplied restore" && !strings.Contains(mustObject(t, store, keys.Authors), reaffirmed.Title) {
					t.Fatal("corrected details did not advance the owned author row")
				}
			}
			restarted, out := testRunner(store, keys, confirmedHitCatalog(hit))
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
				t.Fatalf("restart error=%v notifications=%v", err, out.messages)
			}
			rows, err = storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if err != nil || len(rows) != 3 {
				t.Fatalf("after retry: %+v error=%v", rows, err)
			}
			var titles []string
			for _, row := range rows {
				if row.Author.Name == "作者A" {
					titles = append(titles, row.Author.LatestReleaseTitle)
				}
			}
			want := []string{hit.Title, "元の最新作"}
			if mode == "unapplied restore before reaffirmation" {
				want[1] = hit.Title
				if len(restarted.journal.state.RestoreAttempts) != 1 {
					t.Fatal("reaffirmation discarded an ambiguous restore")
				}
			}
			if !slices.Equal(titles, want) {
				t.Fatalf("manual author copy changed: %v", titles)
			}
		})
	}
}

func TestLaterProductDetailsUpdateAuthorsOfSeenRelease(t *testing.T) {
	for _, mode := range []string{"new card updates", "matched resumed author", "manual title", "previous other work", "other work mobile URL", "other work without URL", "merged rows", "manual change before detail", "manual change on new release", "manual change on existing upcoming", "repeated detail after edit", "manual change during retry"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			hit := sampleKindleHit()
			hit.Authors = []string{"作者A", "作者B"}
			seen := `[{"ASIN":"` + hit.ASIN + `","ReleaseDate":"2026-12-18T00:00:00Z"}]`
			store.Seed(keys.Notified, seen)
			title := hit.Title
			if mode == "manual title" {
				title = "手動編集"
			}
			store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
			if mode != "new card updates" {
				store.Seed(keys.Authors, `[{"Name":"作者A","LatestReleaseTitle":"`+title+`","LatestReleaseDate":"2026-12-18",
					"LatestReleaseURL":"https://www.amazon.co.jp/dp/`+hit.ASIN+`"},{"Name":"作者B"}]`)
			}
			if mode == "merged rows" {
				const row = `{"Name":"作者A","LatestReleaseTitle":"新刊","LatestReleaseDate":"2026-12-18","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5",`
				store.Seed(keys.Authors, "["+row+`"Custom":"a"},`+row+`"Memo":"b"},{"Name":"作者B"}]`)
			}
			editBeforeDetail := mode == "manual change before detail" || mode == "manual change on new release" ||
				mode == "manual change on existing upcoming" || mode == "repeated detail after edit"
			if mode == "manual change on new release" || mode == "manual change on existing upcoming" {
				store.Seed(keys.Notified, "[]")
			}
			if mode == "manual change on existing upcoming" {
				store.Seed(keys.Upcoming, seen)
			}
			if mode == "previous other work" || strings.HasPrefix(mode, "other work ") || editBeforeDetail {
				url := "https://www.amazon.co.jp/dp/B0JN1P7RV5"
				switch mode {
				case "other work mobile URL":
					url = "https://www.amazon.co.jp/gp/aw/d/B0JN1P7RV5"
				case "other work without URL":
					url = ""
				}
				store.Seed(keys.Authors, `[{"Name":"作者A","LatestReleaseTitle":"別作品","LatestReleaseDate":"2026-12-20",
                    "LatestReleaseURL":"`+url+`"},{"Name":"作者B"}]`)
			}
			product := amazon.Product{
				Edition: hit.Edition, Title: "確認した題名", Authors: hit.Authors, ReleaseDate: "2026-12-21", PriceYen: hit.PriceYen,
			}
			catalog := testCatalog{
				products: map[string]amazon.Product{hit.ASIN: product},
				authorHits: map[string]map[string][]amazon.SearchHit{
					"作者A": {"kindle": {hit}}, "作者B": {"books": {{Edition: hit.Edition, LinkedEdition: true}}},
				},
			}
			var wrapped storage.ObjectStore = store
			var conflict *storeBeforePut
			if mode == "manual change during retry" {
				conflict = &storeBeforePut{ObjectStore: store, key: keys.Authors, when: func(body []byte) bool {
					rows, err := storage.DecodeAuthors(body)
					if err != nil {
						t.Fatal(err)
					}
					return slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
						return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == product.Title
					})
				}}
				wrapped = conflict
			}
			runner, out := testRunner(wrapped, keys, catalog)
			conflicted := false
			details := 0
			if mode == "repeated detail after edit" {
				catalog.authorHits["作者A"]["books"] = catalog.authorHits["作者B"]["books"]
			}
			if editBeforeDetail {
				runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(string) {
					details++
					if details == 2 {
						product.ReleaseDate = "2026-12-22"
						catalog.products[hit.ASIN] = product
						return
					}
					store.Seed(keys.Authors, strings.Replace(mustObject(t, store, keys.Authors), "別作品", "手動で指定した別作品", 1))
				}}
			}
			if conflict != nil {
				runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(string) {
					conflict.run = func() {
						conflicted = true
						rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
						if err != nil {
							t.Fatal(err)
						}
						for i := range rows {
							author := &rows[i].Author
							if author.Name == "作者A" {
								author.LatestReleaseTitle = "手動で指定した別作品"
								author.LatestReleaseDate = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
								author.LatestReleaseURL = "https://www.amazon.co.jp/dp/B0JN1P7RV5"
							}
						}
						body, err := storage.EncodeAuthors(rows)
						if err != nil {
							t.Fatal(err)
						}
						store.Seed(keys.Authors, string(body))
					}
				}}
			}
			wantNotices := 0
			if mode == "manual change on new release" {
				wantNotices = 1
			}
			if mode == "matched resumed author" {
				wantNotices = 1
				date, err := time.Parse(time.DateOnly, hit.ReleaseDate)
				if err != nil {
					t.Fatal(err)
				}
				record := runner.bookRecord(amazon.Product{Edition: hit.Edition, Title: hit.Title}, date, book.NewPrice(773), runner.now())
				if _, err := runner.upcoming.InsertIfMissing(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				if err := runner.savePending(candidateWork{
					Kind: NewRelease, Author: "作者A", Kindle: storage.BookRecord{Book: record},
					UpcomingSaved: true, NotificationReady: true, Notify: true,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := runner.Run(t.Context(), NewRelease); err != nil || len(out.messages) != wantNotices {
				t.Fatalf("run error=%v notifications=%v", err, out.messages)
			}
			if mode == "repeated detail after edit" && details != 2 {
				t.Fatalf("product requests=%d", details)
			}
			if conflict != nil && !conflicted {
				t.Fatal("author update did not encounter the concurrent edit")
			}
			authors, err := runner.authors.Authors(t.Context())
			if err != nil || len(authors) != 2 {
				t.Fatalf("authors=%+v error=%v", authors, err)
			}
			for _, author := range authors {
				wantTitle, wantDate := product.Title, product.ReleaseDate
				if mode == "manual title" && author.Name == "作者A" {
					wantTitle, wantDate = title, hit.ReleaseDate
				}
				if (mode == "manual change during retry" || editBeforeDetail) && author.Name == "作者A" {
					wantTitle, wantDate = "手動で指定した別作品", "2026-12-20"
				}
				if author.LatestReleaseTitle != wantTitle || author.LatestReleaseDate.Format(time.DateOnly) != wantDate {
					t.Fatalf("unexpected later author update: %+v", author)
				}
			}
		})
	}
}

type interruptAfterNotification struct{ r *Runner }

func (f interruptAfterNotification) Notify(context.Context, string) error {
	f.r.journal.rename = func(string, string) error { return errors.New("failed after notification") }
	return nil
}

func TestInterruptedNotificationRetainsAuthorObservation(t *testing.T) {
	store, keys := checkFixtures()
	x := sampleKindleHit()
	x.Authors = []string{"A", "B"}
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Y","LatestReleaseDate":"2026-12-20","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0JN1P7RV5"},{"Name":"B"}]`)
	path := filepath.Join(t.TempDir(), "cand.json")
	first, _ := testRunner(store, keys, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"A": {"kindle": {x}}}})
	first.journal = NewCandidateJournal(path)
	first.notify = interruptAfterNotification{first}
	if err := first.Run(t.Context(), NewRelease); err == nil || !first.journal.state.Pending[x.ASIN].NotificationStarted {
		t.Fatal(err)
	}
	x.ReleaseDate = "2026-12-21"
	c := confirmedHitCatalog(x)
	c.authorHits = map[string]map[string][]amazon.SearchHit{"A": {"kindle": {sampleKindleHit()}}, "B": {"books": {{Edition: x.Edition, LinkedEdition: true}}}}
	c.authorHits["A"]["kindle"][0].Authors = x.Authors
	r, out := testRunner(store, keys, c)
	r.journal = NewCandidateJournal(path)
	r.catalog = catalogBeforeProduct{testCatalog: c, before: func(string) {
		if !r.journal.state.Seen[x.ASIN] {
			t.Fatal("not resumed")
		}
		store.Seed(keys.Authors, strings.Replace(mustObject(t, store, keys.Authors), `"Y"`, `"ManualTitle"`, 1))
	}}
	if err := r.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 {
		t.Fatal(err, out.messages)
	}
	got := mustObject(t, store, keys.Authors)
	if !strings.Contains(got, "ManualTitle") {
		t.Errorf("lost manual edit: %s", got)
	}
}

func TestLaterDetailsPreserveManualCopyOfAnotherUpcomingBook(t *testing.T) {
	store, keys := checkFixtures()
	x, y := sampleKindleHit(), sampleKindleHit()
	y.Title, y.ASIN, y.ReleaseDate = "Y", "B0JN1P7RV5", "2026-12-20"
	store.Seed(keys.Upcoming, `[{"ASIN":"B0JN1P7RV5","Title":"Y","ReleaseDate":"2026-12-20","CurrentPrice":773}]`)
	store.Seed(keys.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"}]`)
	p := x
	p.ReleaseDate = "2026-12-21"
	c := confirmedHitCatalog(p)
	c.hits = map[string][]amazon.SearchHit{"kindle": {y, x}, "books": {{Edition: x.Edition, LinkedEdition: true}}}
	r, _ := testRunner(store, keys, c)
	r.catalog = catalogBeforeProduct{testCatalog: c, before: func(string) {
		rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
		if err != nil || len(rows) != 1 || rows[0].Author.LatestReleaseTitle != "Y" {
			t.Fatal(err, rows)
		}
		body, err := storage.EncodeAuthors(append(rows, rows[0]))
		if err != nil {
			t.Fatal(err)
		}
		store.Seed(keys.Authors, string(body))
	}}
	if err := r.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	got := mustObject(t, store, keys.Authors)
	if !strings.Contains(got, y.ASIN) || !strings.Contains(got, p.ReleaseDate) {
		t.Fatalf("expected corrected X and manual Y copy: %s", got)
	}
}

func TestAuthorObservationRecognizesInterveningNotifiedWriteAfterRestart(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"O","LatestReleaseDate":"2026-12-19"}]`)
	x := sampleKindleHit()
	x.Authors = []string{"A"}
	y := x
	y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-20"
	s.Seed(k.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-20"}]`)
	p := t.TempDir() + "/journal"
	r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}})
	r.journal = NewCandidateJournal(p)
	if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !strings.Contains(mustObject(t, s, k.Authors), y.ASIN) {
		t.Fatal(err)
	}
	x.ReleaseDate = "2026-12-21"
	r, _ = testRunner(s, k, confirmedHitCatalog(x))
	r.journal = NewCandidateJournal(p)
	if err := r.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, s, k.Authors); !strings.Contains(got, x.ReleaseDate) {
		t.Errorf("stale author %s, upcoming %s", got, mustObject(t, s, k.Upcoming))
	}
}

func TestNotifiedFailurePreservesManualReversalOfAuthorUpdate(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{true: "removed", false: "retained"}[removed], func(t *testing.T) {
			s, k := checkFixtures()
			x := sampleKindleHit()
			s.Seed(k.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"}]`)
			old := mustObject(t, s, k.Authors)
			p := t.TempDir() + "/journal"
			r, _ := testRunner(&failPutOnce{ObjectStore: s, key: k.Notified}, k, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x}}})
			r.journal = NewCandidateJournal(p)
			if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !strings.Contains(mustObject(t, s, k.Authors), x.ASIN) {
				t.Fatal(err)
			}
			s.Seed(k.Authors, old)
			if removed {
				s.Seed(k.Upcoming, "[]")
			}
			r, _ = testRunner(s, k, testCatalog{})
			r.journal = NewCandidateJournal(p)
			if err := r.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			if got := mustObject(t, s, k.Authors); strings.Contains(got, x.ASIN) {
				t.Errorf("restored manual deletion %s", got)
			}
			s.Seed(k.Authors, strings.TrimSuffix(old, "]")+`,{"Name":"新しい共著者"}]`)
			x.Authors = append(x.Authors, "新しい共著者")
			catalog := confirmedHitCatalog(x)
			catalog.hits = map[string][]amazon.SearchHit{"kindle": {x}, "books": {{Edition: x.Edition, LinkedEdition: true}}}
			r, out := testRunner(s, k, catalog)
			r.journal = NewCandidateJournal(p)
			if err := r.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 {
				t.Fatal(err, out.messages)
			}
			authors, err := r.authors.Authors(t.Context())
			if err != nil || len(authors) != 2 {
				t.Fatal(err, authors)
			}
			for _, author := range authors {
				if strings.Contains(author.LatestReleaseURL, x.ASIN) != (author.Name == "新しい共著者") {
					t.Fatal(author)
				}
			}
		})
	}
}

func TestAuthorObservationSurvivesRejectedWrite(t *testing.T) {
	for _, target := range []string{"Notified", "Upcoming", "ExistingUpcoming", "ExistingUpcomingAfterWrite"} {
		t.Run(target, func(t *testing.T) {
			store, keys := checkFixtures()
			x := sampleKindleHit()
			x.Authors = []string{"A"}
			store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Y","LatestReleaseDate":"2026-12-20","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0JN1P7RV5"}]`)
			path := filepath.Join(t.TempDir(), "candidates.json")
			key := keys.Notified
			manual := strings.Replace(mustObject(t, store, keys.Authors), `"Y"`, `"Manual Y"`, 1)
			if target == "ExistingUpcomingAfterWrite" {
				store.Seed(keys.Authors, `[{"Name":"A"}]`)
			}
			if strings.HasPrefix(target, "ExistingUpcoming") {
				store.Seed(keys.Upcoming, `[{"ASIN":"`+x.ASIN+`","ReleaseDate":"2026-12-18","CurrentPrice":773}]`)
			}
			if target == "Upcoming" {
				key = keys.Upcoming
			}
			r, _ := testRunner(&failPutOnce{ObjectStore: store, key: key}, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x}}})
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || r.journal.state.Pending[x.ASIN].UpcomingSaved != (target != "Upcoming") {
				t.Fatal(err)
			}
			pending := r.journal.state.Pending[x.ASIN]
			if target == "ExistingUpcomingAfterWrite" {
				if len(pending.AuthorReleaseWrites["A"]) == 0 || !strings.Contains(mustObject(t, store, keys.Authors), x.ASIN) {
					t.Fatal("missing acknowledged write")
				}
			} else if len(pending.AuthorObservations["A"]) == 0 {
				t.Fatal("missing observations")
			}
			store.Seed(keys.Authors, manual)
			x.ReleaseDate = "2026-12-21"
			c := confirmedHitCatalog(x)
			c.hits = map[string][]amazon.SearchHit{"books": {{Edition: x.Edition, LinkedEdition: true}}}
			r, _ = testRunner(store, keys, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			got := mustObject(t, store, keys.Authors)
			if !strings.Contains(got, "Manual Y") {
				t.Error(got)
			}
		})
	}
}

func TestLaterDetailsPreserveCopyOfReplacedWork(t *testing.T) {
	store, keys := checkFixtures()
	x, y, z := sampleKindleHit(), sampleKindleHit(), sampleKindleHit()
	y.Title, y.ReleaseDate, y.ASIN = "Y", "2026-12-20", "B0JN1P7RV5"
	z.Title, z.ReleaseDate, z.ASIN = "Z", "2026-12-21", "B0KN1P7RV5"
	store.Seed(keys.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"},{"ASIN":"B0JN1P7RV5","ReleaseDate":"2026-12-20"},{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-21"},{"ASIN":"B0LN1P7RV5","ReleaseDate":"2026-12-22"}]`)
	w := z
	w.ASIN, w.Title, w.ReleaseDate = "B0LN1P7RV5", "W", "2026-12-22"
	d := x
	d.ReleaseDate = "2026-12-23"
	c := confirmedHitCatalog(d)
	c.hits = map[string][]amazon.SearchHit{"kindle": {x, y, z, w}, "books": {{Edition: x.Edition, LinkedEdition: true}}}
	var prior []storage.AuthorRecord
	capture := func() {
		rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
		if err != nil || len(rows) != 1 {
			t.Fatal(err, rows)
		}
		prior = append(prior, rows[0])
	}
	first := &storeBeforePut{ObjectStore: store, key: keys.Authors, when: func(body []byte) bool { return strings.Contains(string(body), y.ASIN) }, run: capture}
	wrap := &storeBeforePut{ObjectStore: first, key: keys.Authors, when: func(body []byte) bool { return strings.Contains(string(body), z.ASIN) }, run: capture}
	r, _ := testRunner(wrap, keys, c)
	r.catalog = catalogBeforeProduct{testCatalog: c, before: func(string) {
		rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
		if err != nil || rows[0].Author.LatestReleaseTitle != "W" {
			t.Fatal(err, rows)
		}
		body, err := storage.EncodeAuthors(append(rows, prior...))
		if err != nil {
			t.Fatal(err)
		}
		store.Seed(keys.Authors, string(body))
	}}
	if err := r.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	got := mustObject(t, store, keys.Authors)
	if !strings.Contains(got, x.ReleaseDate) || !strings.Contains(got, y.ASIN) || !strings.Contains(got, d.ReleaseDate) {
		t.Error(got)
	}
}

func TestRejectedMergedWorkLeavesManualPredecessorSeparate(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"A","LatestReleaseTitle":"Y","LatestReleaseDate":"2026-12-20","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0JN1P7RV5","Memo":"manual"},{"Name":"B"}]`)
	x, y := sampleKindleHit(), sampleKindleHit()
	x.ASIN, x.Title, x.Authors = "B0HN1P7RV5", "X", []string{"A"}
	y.Title, y.ReleaseDate, y.ASIN, y.Authors = "Y", "2026-12-20", "B0JN1P7RV5", x.Authors
	path := filepath.Join(t.TempDir(), "candidates.json")
	step := func(s storage.ObjectStore, c testCatalog, fail bool) {
		r, _ := testRunner(s, keys, c)
		r.journal = NewCandidateJournal(path)
		err := r.Run(t.Context(), NewRelease)
		if fail && !errors.Is(err, storage.ErrWriteRejected) || !fail && err != nil {
			t.Fatal(err)
		}
	}
	rej := rejectUpcomingStore{ObjectStore: store}
	step(rej, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}}, true)
	x.ReleaseDate = "2026-12-21"
	c := confirmedHitCatalog(x)
	c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	step(rej, c, true)
	y.Authors = []string{"B"}
	c = confirmedHitCatalog(x)
	c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	step(store, c, false)
	rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
	if err != nil || len(rows) != 3 || strings.Contains(mustObject(t, store, keys.Authors), "2026-12-18") {
		t.Errorf("total %d", len(rows))
	}
}

func TestLaterProductDetailsAdvanceAuthorAfterAnotherWorkWasWritten(t *testing.T) {
	store, keys := checkFixtures()
	x, y := sampleKindleHit(), sampleKindleHit()
	x.Title, x.ReleaseDate = "作品X", "2026-12-18"
	y.ASIN, y.Title, y.ReleaseDate = "B0JN1P7RV5", "作品Y", "2026-12-20"
	catalog := confirmedHitCatalog(x)
	product := catalog.products[x.ASIN]
	product.ReleaseDate = "2026-12-21"
	catalog.products[x.ASIN] = product
	catalog.hits = map[string][]amazon.SearchHit{
		"kindle": {x, y}, "books": {{Edition: x.Edition, LinkedEdition: true}},
	}
	store.Seed(keys.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"},
		{"ASIN":"B0JN1P7RV5","ReleaseDate":"2026-12-20"}]`)
	runner, out := testRunner(store, keys, catalog)
	if err := runner.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 {
		t.Fatalf("run error=%v notifications=%v", err, out.messages)
	}
	authors, err := runner.authors.Authors(t.Context())
	if err != nil || len(authors) != 1 || authors[0].LatestReleaseTitle != x.Title ||
		authors[0].LatestReleaseDate.Format(time.DateOnly) != product.ReleaseDate {
		t.Fatalf("fresh release was skipped: %+v, %v", authors, err)
	}
}

func TestResumedNotificationKeepsInterveningAuthorUpdateForLaterDetails(t *testing.T) {
	store, keys := checkFixtures()
	x := sampleKindleHit()
	x.Authors = []string{"A"}
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"O","LatestReleaseDate":"2026-12-19","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0JN1P7RV5"}]`)
	path := t.TempDir() + "/candidates.json"
	y := x
	y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-20"
	r, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Notified}, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}})
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !r.journal.state.Pending[x.ASIN].UpcomingSaved {
		t.Fatal(err)
	}
	if !strings.Contains(mustObject(t, store, keys.Authors), y.ASIN) || !r.journal.state.Seen[y.ASIN] {
		t.Fatal(mustObject(t, store, keys.Authors))
	}
	x.ReleaseDate = "2026-12-21"
	c := confirmedHitCatalog(x)
	c.hits = map[string][]amazon.SearchHit{"books": {{Edition: x.Edition, LinkedEdition: true}}}
	r, _ = testRunner(store, keys, c)
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	got := mustObject(t, store, keys.Authors)
	if !strings.Contains(got, x.ReleaseDate) {
		t.Error(got)
	}
}

func TestResumedCoauthorsRecognizeCompletedWork(t *testing.T) {
	store, keys := checkFixtures()
	x := sampleKindleHit()
	x.Authors = []string{"A", "B"}
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"O","LatestReleaseDate":"2026-12-19","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0JN1P7RV5"},{"Name":"B"}]`)
	path := t.TempDir() + "/candidates.json"
	y := x
	y.Authors = []string{"A"}
	y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-20"
	r, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming}, keys, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"A": {"kindle": {x, y}}}})
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !r.journal.state.Pending[x.ASIN].canRefreshUpcoming() {
		t.Fatal(err)
	}
	if !strings.Contains(mustObject(t, store, keys.Authors), y.ASIN) || !r.journal.state.Seen[y.ASIN] {
		t.Fatal(mustObject(t, store, keys.Authors))
	}
	x.ReleaseDate = "2026-12-21"
	c := confirmedHitCatalog(x)

	r, _ = testRunner(store, keys, c)
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	got := mustObject(t, store, keys.Authors)
	if strings.Count(got, x.ReleaseDate) != 2 {
		t.Error(got)
	}
}

func TestLaterDetailAdvancesAfterApplicationRestoredPreviousWork(t *testing.T) {
	const older = `{"Name":"A","LatestReleaseTitle":"Older","LatestReleaseDate":"2026-12-17","Extra":"keep2"},`
	for _, tc := range []struct {
		name, extra string
		manualCopy  bool
	}{
		{"single", "", false},
		{"merged", older, false},
		{"manual copy after another work", older, true},
	} {
		for _, url := range []string{"", "https://www.amazon.co.jp/gp/aw/d/B0JN1P7RV5", "https://www.amazon.co.jp/dp/B0JN1P7RV5"} {
			t.Run(tc.name+"/"+url, func(t *testing.T) {
				s, k := checkFixtures()
				old := `{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-19","LatestReleaseURL":"` + url + `","Memo":"keep"}`
				s.Seed(k.Authors, `[`+tc.extra+old+`]`)
				x := sampleKindleHit()
				x.Authors = []string{"A"}
				p := t.TempDir() + "/journal"
				for i, date := range []string{"2026-12-20", "2026-12-21", "2026-12-18", "2026-12-22"} {
					x.ReleaseDate = date
					c := confirmedHitCatalog(x)
					if i == 0 {
						c.hits = map[string][]amazon.SearchHit{"kindle": {x}}
					} else if i == 2 && tc.manualCopy {
						y := x
						y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-20"
						s.Seed(k.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-20"}]`)
						c.hits = map[string][]amazon.SearchHit{"kindle": {y}}
					}
					var store storage.ObjectStore = rejectUpcomingStore{ObjectStore: s}
					if i == 3 {
						store = s
					}
					r, _ := testRunner(store, k, c)
					r.journal = NewCandidateJournal(p)
					err := r.Run(t.Context(), NewRelease)
					if i < 3 && !errors.Is(err, storage.ErrWriteRejected) || i == 3 && err != nil {
						t.Fatal(err)
					}
					authors := mustObject(t, s, k.Authors)
					if i < 2 && !strings.Contains(authors, date) || i == 2 && !tc.manualCopy && !strings.Contains(authors, "Old") {
						t.Fatal(authors)
					}
					if i == 2 && tc.manualCopy {
						if !strings.Contains(authors, "B0KN1P7RV5") || strings.Contains(authors, "Old") {
							t.Fatal(authors)
						}
						s.Seed(k.Authors, strings.TrimSuffix(authors, "]")+","+old+"]")
					}
					if !strings.Contains(authors, `"keep"`) || tc.extra != "" && !strings.Contains(authors, "keep2") {
						t.Fatal(authors)
					}
					if i == 3 && (!strings.Contains(authors, date) || strings.Contains(authors, "Old") != tc.manualCopy) {
						t.Errorf("authors=%s upcoming=%s", authors, mustObject(t, s, k.Upcoming))
					}
				}
			})
		}
	}
}

func TestNewBookUpdatesRowsPartiallyRestoredByAnotherBook(t *testing.T) {
	for _, status := range []string{"new", "notified", "pending", "manual rollback"} {
		store, keys := checkFixtures()
		const original = `[{"Name":"A","LatestReleaseDate":"2026-12-17","Extra":"keep"},{"Name":"A","LatestReleaseDate":"2026-12-19","Memo":"retain"}]`
		store.Seed(keys.Authors, original)
		path := filepath.Join(t.TempDir(), "journal")
		x := sampleKindleHit()
		x.Authors, x.ReleaseDate = []string{"A"}, "2026-12-20"
		c := confirmedHitCatalog(x)
		c.hits = map[string][]amazon.SearchHit{"kindle": {x}}
		y := x
		y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-18"
		pending := status == "pending" || status == "manual rollback"
		if pending {
			c.hits["kindle"] = append(c.hits["kindle"], y)
		}
		first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, c)
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
			t.Fatal(err)
		}
		x.ReleaseDate = "2026-12-18"
		y.ReleaseDate = "2026-12-21"
		if status == "manual rollback" {
			store.Seed(keys.Authors, original)
		}
		if status == "notified" {
			store.Seed(keys.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-21"}]`)
		}
		c = confirmedHitCatalog(x)
		if pending {
			c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
		} else {
			c.hits = map[string][]amazon.SearchHit{"kindle": {y}}
		}
		runner, _ := testRunner(store, keys, c)
		runner.journal = NewCandidateJournal(path)
		if err := runner.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
		authors := mustObject(t, store, keys.Authors)
		if status == "manual rollback" {
			if strings.Contains(authors, y.ASIN) || !strings.Contains(authors, "2026-12-19") {
				t.Fatal(authors)
			}
			continue
		}
		if !strings.Contains(authors, y.ASIN) || strings.Contains(authors, "2026-12-19") || !strings.Contains(authors, "keep") || !strings.Contains(authors, "retain") {
			t.Fatal(status, authors)
		}
	}
}

func TestReleaseCorrectionUpdatesRemainingUnchangedAuthorRow(t *testing.T) {
	for _, notified := range []bool{false, true} {
		s, k := checkFixtures()
		s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-19","Memo":"one"},{"Name":"A","LatestReleaseTitle":"Older","LatestReleaseDate":"2026-12-16","Memo":"two"}]`)
		x := sampleKindleHit()
		x.Authors = []string{"A"}
		p := t.TempDir() + "/journal"
		pending := x
		pending.ASIN, pending.ReleaseDate = "B0KN1P7RV5", "2026-12-15"
		hits := []amazon.SearchHit{x}
		if notified {
			s.Seed(k.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"}]`)
			hits = []amazon.SearchHit{pending, x}
		}
		r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": hits}})
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
			t.Fatal(err)
		}
		rows, err := storage.DecodeAuthors([]byte(mustObject(t, s, k.Authors)))
		if err != nil || len(rows) != 2 {
			t.Fatal(err, rows)
		}
		for _, row := range rows {
			if row.Author.LatestReleaseTitle == "Old" {
				body, err := storage.EncodeAuthors([]storage.AuthorRecord{row})
				if err != nil {
					t.Fatal(err)
				}
				s.Seed(k.Authors, string(body))
			}
		}
		x.ReleaseDate = "2026-12-21"
		c := confirmedHitCatalog(x)
		var source storage.ObjectStore = s
		if notified {
			source = rejectUpcomingStore{ObjectStore: s}
			c.products[pending.ASIN] = confirmedHitCatalog(pending).products[pending.ASIN]
			c.hits = map[string][]amazon.SearchHit{"kindle": {{Edition: x.Edition, LinkedEdition: true}}}
		}
		r, _ = testRunner(source, k, c)
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); notified && !errors.Is(err, storage.ErrWriteRejected) || !notified && err != nil {
			t.Fatal(err)
		}
		if got := mustObject(t, s, k.Authors); !strings.Contains(got, "2026-12-21") || !strings.Contains(got, "one") || strings.Contains(got, "two") {
			t.Error(got)
		}
	}
}

func TestPostponedBookPreservesManualTitleOnAnotherRow(t *testing.T) {
	for _, mode := range []string{"normal", "pending", "resumed", "detail only", "unchanged", "mobile"} {
		store, keys := checkFixtures()
		hit := sampleKindleHit()
		hit.Title, hit.Authors = "Y", []string{"A"}
		url := "https://www.amazon.co.jp/dp/B0HN1P7RV5"
		if mode == "mobile" {
			url = "https://www.amazon.co.jp/gp/aw/d/B0HN1P7RV5"
		}
		other := `{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-17","Memo":"second"}`
		if mode == "unchanged" {
			other = `{"Name":"A","LatestReleaseTitle":"Y","LatestReleaseDate":"2026-12-21","LatestReleaseURL":"` + url + `","Memo":"second"}`
		}
		store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Manual","LatestReleaseDate":"2026-12-18","LatestReleaseURL":"`+url+`","Memo":"first"},`+other+`]`)
		store.Seed(keys.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"}]`)
		detail := hit
		detail.ReleaseDate = "2026-12-21"
		path := filepath.Join(t.TempDir(), "journal")
		x := hit
		x.ASIN, x.Title, x.ReleaseDate = "B0KN1P7RV5", "X", "2026-12-16"
		for i := range 2 {
			catalog := confirmedHitCatalog(detail)
			catalog.products[x.ASIN] = confirmedHitCatalog(x).products[x.ASIN]
			catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}, "books": {{Edition: hit.Edition, LinkedEdition: true}}}
			withPending := mode == "resumed" || mode == "pending" || mode == "detail only"
			if i == 0 && withPending {
				catalog.hits["kindle"] = []amazon.SearchHit{x, hit}
			}
			if i == 1 && (mode == "detail only" || mode == "unchanged" || mode == "mobile") {
				delete(catalog.hits, "kindle")
			}
			var source storage.ObjectStore = store
			rejected := withPending && (i == 0 || mode == "pending")
			if rejected {
				source = rejectUpcomingStore{ObjectStore: store}
			}
			runner, out := testRunner(source, keys, catalog)
			runner.journal = NewCandidateJournal(path)
			if err := runner.Run(t.Context(), NewRelease); rejected && !errors.Is(err, storage.ErrWriteRejected) || !rejected && err != nil || strings.Contains(strings.Join(out.messages, " "), hit.ASIN) {
				t.Fatal(err, out.messages)
			}
			rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if err != nil || len(rows) != 2 {
				t.Fatal(err, rows)
			}
			for _, row := range rows {
				title, date := detail.Title, detail.ReleaseDate
				if string(row.Extra["Memo"]) == `"first"` {
					title, date = "Manual", hit.ReleaseDate
				}
				if row.Author.LatestReleaseTitle != title || row.Author.LatestReleaseDate.Format(time.DateOnly) != date {
					t.Fatal(mode, i, row)
				}
			}
		}
	}
}

func TestPostponedNotifiedBookRequiresDetailsAndUnchangedAuthor(t *testing.T) {
	for _, mode := range []string{"card only", "confirmed", "stale title", "edited", "renamed", "renamed with card", "renamed after match", "renamed on resume", "renamed after conflict", "renamed on resume with conflict", "manual title"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			hit := sampleKindleHit()
			link := amazon.SearchHit{Edition: hit.Edition, LinkedEdition: true}
			catalog := confirmedHitCatalog(hit)
			catalog.hits = map[string][]amazon.SearchHit{"kindle": {link}}
			path := filepath.Join(t.TempDir(), "journal")
			var target storage.ObjectStore = store
			var wantErr error
			firstNotices := 1
			resume := strings.HasPrefix(mode, "renamed on resume")
			conflict := strings.HasSuffix(mode, "conflict")
			merged := mode == "renamed after match" || resume || conflict
			if merged {
				row := `{"Name":"篠浦知螺","LatestReleaseTitle":"` + hit.Title + `","LatestReleaseURL":"https://www.amazon.co.jp/gp/aw/d/` + hit.ASIN + `?tag=test","LatestReleaseDate":"` + hit.ReleaseDate + `"`
				store.Seed(keys.Authors, "["+row+`,"Memo":"keep"},`+row+`,"Other":"second"}]`)
			}
			if resume {
				target, wantErr, firstNotices = rejectUpcomingStore{ObjectStore: store}, storage.ErrWriteRejected, 0
			}
			if conflict {
				rows := strings.TrimSuffix(mustObject(t, store, keys.Authors), "]") + `,{"Name":"別著者","Memo":"original"}]`
				store.Seed(keys.Authors, rows)
				target = &storeBeforePut{ObjectStore: target, key: keys.Authors, run: func() {
					store.Seed(keys.Authors, strings.Replace(rows, "original", "concurrent", 1))
				}}
			}
			runner, out := testRunner(target, keys, catalog)
			runner.journal = NewCandidateJournal(path)
			if err := runner.Run(t.Context(), NewRelease); !errors.Is(err, wantErr) || len(out.messages) != firstNotices {
				t.Fatal(err, out.messages)
			}
			hit.ReleaseDate = "2026-12-21"
			renamed := strings.HasPrefix(mode, "renamed")
			if mode == "manual title" {
				store.Seed(keys.Authors, strings.ReplaceAll(mustObject(t, store, keys.Authors), hit.Title, "手動題名"))
			}
			if renamed || mode == "manual title" {
				hit.Title = "正式題名"
			}
			catalog = confirmedHitCatalog(hit)
			card := hit
			if mode == "stale title" {
				card.Title, card.ReleaseDate = "旧題名", "2026-12-20"
			}
			catalog.hits = map[string][]amazon.SearchHit{"kindle": {card}}
			if mode == "renamed" || mode == "manual title" || conflict {
				delete(catalog.hits, "kindle")
			}
			if mode != "card only" {
				catalog.hits["books"] = []amazon.SearchHit{link}
			}
			if resume {
				catalog.hits = nil
			}
			runner, out = testRunner(store, keys, catalog)
			runner.journal = NewCandidateJournal(path)
			if mode == "edited" {
				runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(string) {
					store.Seed(keys.Authors, strings.ReplaceAll(mustObject(t, store, keys.Authors), "keep", "manual"))
				}}
			}
			if err := runner.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1-firstNotices {
				t.Fatal(err, out.messages)
			}
			got := mustObject(t, store, keys.Authors)
			if conflict && !strings.Contains(got, "concurrent") {
				t.Fatal(got)
			}
			if merged &&
				(!strings.Contains(got, "keep") || !strings.Contains(got, "second") || strings.Count(got, "正式題名") != 1) {
				t.Fatal(got)
			}
			if strings.Contains(got, hit.ReleaseDate) != (mode == "confirmed" || mode == "stale title" || renamed) ||
				strings.Contains(got, "manual") != (mode == "edited") || strings.Contains(got, "正式題名") != renamed ||
				strings.Contains(got, "手動題名") != (mode == "manual title") {
				t.Fatal(got)
			}
		})
	}
}

func TestOldSearchCardCannotUndoCompletedReleaseDetails(t *testing.T) {
	for _, staleDate := range []string{"2026-12-17", "2026-12-23", "identical"} {
		s, k := checkFixtures()
		x := sampleKindleHit()
		y := x
		y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Detail", "2026-12-20"
		s.Seed(k.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-20"}]`)
		p := t.TempDir() + "/journal"
		c := confirmedHitCatalog(y)
		card := y
		card.Title, card.ReleaseDate = "stale", staleDate
		if staleDate == "identical" {
			card = y
		}
		c.hits = map[string][]amazon.SearchHit{"kindle": {x, card}, "books": {{Edition: y.Edition, LinkedEdition: true}}}
		r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, c)
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !strings.Contains(mustObject(t, s, k.Authors), y.Title) {
			t.Fatal(err)
		}

		if staleDate == "identical" {
			card.Title, card.ReleaseDate = "stale", "2026-12-23"
		}
		c = confirmedHitCatalog(x)
		c.hits = map[string][]amazon.SearchHit{"kindle": {card}}
		r, _ = testRunner(rejectUpcomingStore{ObjectStore: s}, k, c)
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
			t.Fatal(err)
		}
		if got := mustObject(t, s, k.Authors); !strings.Contains(got, "Detail") {
			t.Error(got)
		}
	}
}

func TestVerifiedBookWithoutAuthorWriteResistsStaleCard(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseDate":"2026-12-21","LatestReleaseTitle":"Old"}]`)
	x := sampleKindleHit()
	x.Authors = []string{"A"}
	y := x
	y.Title, y.ASIN, y.ReleaseDate = "Detail", "B0KN1P7RV5", "2026-12-20"
	path := filepath.Join(t.TempDir(), "journal")
	source := rejectedCandidateStore{ObjectStore: store, key: keys.Upcoming, asin: x.ASIN}
	for i := range 4 {
		var target storage.ObjectStore = source
		want := storage.ErrPreconditionFailed
		if i >= 2 {
			target, want = store, nil
		}
		c := confirmedHitCatalog(y)
		if i == 0 {
			c.hits = map[string][]amazon.SearchHit{"kindle": {x, {Edition: y.Edition, LinkedEdition: true}}}
		} else {
			c = confirmedHitCatalog(x)
			y.ReleaseDate = "2026-12-23"
			if i != 2 {
				c.hits = map[string][]amazon.SearchHit{"kindle": {y}}
			}
		}
		runner, _ := testRunner(target, keys, c)
		runner.journal = NewCandidateJournal(path)
		if err := runner.Run(t.Context(), NewRelease); !errors.Is(err, want) || !strings.Contains(mustObject(t, store, keys.Notified), y.ASIN) || !strings.Contains(mustObject(t, store, keys.Authors), "Old") {
			t.Fatal(err, mustObject(t, store, keys.Authors))
		}
	}
	c := confirmedHitCatalog(y)
	c.hits = map[string][]amazon.SearchHit{"kindle": {y}, "books": {{Edition: y.Edition, LinkedEdition: true}}}
	runner, out := testRunner(store, keys, c)
	runner.journal = NewCandidateJournal(path)
	if err := runner.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 || !strings.Contains(mustObject(t, store, keys.Authors), y.ASIN) {
		t.Fatal(err, out.messages, mustObject(t, store, keys.Authors))
	}
}

func TestVerifiedBookCanBecomeLatestAfterAnotherReleaseMovesEarlier(t *testing.T) {
	for _, earlierWrite := range []bool{false, true} {
		store, keys := checkFixtures()
		store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseDate":"2026-12-19","LatestReleaseTitle":"Old"}]`)
		path := filepath.Join(t.TempDir(), "journal")
		x := sampleKindleHit()
		x.Authors, x.Title, x.ReleaseDate = []string{"A"}, "X", "2026-12-24"
		y := x
		y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-20"
		link := amazon.SearchHit{Edition: y.Edition, LinkedEdition: true}
		run := func(target storage.ObjectStore, c testCatalog, want error, date string, notices int) {
			t.Helper()
			r, out := testRunner(target, keys, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); !errors.Is(err, want) || len(out.messages) != notices {
				t.Fatal(err, out.messages)
			}
			authors, err := r.authors.Authors(t.Context())
			if err != nil || len(authors) != 1 || authors[0].LatestReleaseDate.Format(time.DateOnly) != date {
				t.Fatal(err, authors)
			}
		}
		reject := rejectedCandidateStore{ObjectStore: store, key: keys.Upcoming, asin: x.ASIN}
		restored, notices := "2026-12-19", 1
		if earlierWrite {
			x.ReleaseDate = "2026-12-16"
			c := confirmedHitCatalog(y)
			c.hits = map[string][]amazon.SearchHit{"kindle": {x, link}}
			run(reject, c, storage.ErrPreconditionFailed, y.ReleaseDate, 1)
			restored, notices = y.ReleaseDate, 0
			x.ReleaseDate, y.ReleaseDate = "2026-12-24", "2026-12-21"
		}
		c := confirmedHitCatalog(y)
		c.products[x.ASIN] = confirmedHitCatalog(x).products[x.ASIN]
		c.hits = map[string][]amazon.SearchHit{"kindle": {x, link}}
		run(reject, c, storage.ErrPreconditionFailed, x.ReleaseDate, notices)
		x.ReleaseDate = "2026-12-18"
		run(store, confirmedHitCatalog(x), nil, restored, 1)
		c.hits = map[string][]amazon.SearchHit{"books": {link}}
		run(store, c, nil, y.ReleaseDate, 0)
	}
}

func TestRepeatedDetailUpdatesOnlyTheRemainingAuthorRow(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-19","Memo":"one"},
		{"Name":"A","LatestReleaseTitle":"X","LatestReleaseDate":"2026-12-17","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5","Memo":"two"}]`)
	s.Seed(k.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"},{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-20"}]`)
	path := filepath.Join(t.TempDir(), "journal")
	x := sampleKindleHit()
	x.Title, x.Authors = "X", []string{"A"}
	y := x
	y.Title, y.ASIN, y.ReleaseDate = "Y", "B0KN1P7RV5", "2026-12-20"
	c := confirmedHitCatalog(x)
	c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	x.ReleaseDate = "2026-12-24"
	link := amazon.SearchHit{Edition: y.Edition, LinkedEdition: true}
	c.hits = map[string][]amazon.SearchHit{"kindle": {x, link}, "books": {{Edition: x.Edition, LinkedEdition: true}}}
	for _, count := range []int{1, 2} {
		r, out := testRunner(s, k, c)
		r.journal = NewCandidateJournal(path)
		if err := r.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 {
			t.Fatal(err, out.messages)
		}
		got := mustObject(t, s, k.Authors)
		if strings.Count(got, y.ASIN) != count || !strings.Contains(got, "one") || !strings.Contains(got, "two") {
			t.Fatal(got)
		}
		c.hits = map[string][]amazon.SearchHit{"books": {link}}
	}
}

func TestRecheckingDetailsPreservesManualAuthorRows(t *testing.T) {
	for _, mode := range []string{"manual title", "reverted", "other pending", "other pending with new row"} {
		t.Run(mode, func(t *testing.T) {
			s, k := checkFixtures()
			const original = `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-17","Memo":"one"}]`
			s.Seed(k.Authors, original)
			if mode == "manual title" {
				s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Manual","LatestReleaseDate":"2026-12-18","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5","Memo":"two"},`+original[1:])
			}
			s.Seed(k.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"}]`)
			path := filepath.Join(t.TempDir(), "journal")
			card := sampleKindleHit()
			card.Authors = []string{"A"}
			detail := card
			detail.ReleaseDate = "2026-12-21"
			x := card
			x.ASIN, x.ReleaseDate = "B0KN1P7RV5", "2026-12-16"
			link := amazon.SearchHit{Edition: card.Edition, LinkedEdition: true}
			run := func(target storage.ObjectStore, cards []amazon.SearchHit, want error) string {
				t.Helper()
				c := confirmedHitCatalog(detail)
				c.products[x.ASIN] = confirmedHitCatalog(x).products[x.ASIN]
				c.hits = map[string][]amazon.SearchHit{"kindle": cards, "books": {link}}
				r, _ := testRunner(target, k, c)
				r.journal = NewCandidateJournal(path)
				if err := r.Run(t.Context(), NewRelease); !errors.Is(err, want) {
					t.Fatal(err)
				}
				return mustObject(t, s, k.Authors)
			}
			if got := run(s, []amazon.SearchHit{card}, nil); !strings.Contains(got, detail.ReleaseDate) {
				t.Fatal(got)
			}
			if mode != "manual title" {
				s.Seed(k.Authors, original)
			}
			if mode == "other pending with new row" {
				s.Seed(k.Authors, original[:len(original)-1]+`,{"Name":"A","LatestReleaseTitle":"Other","LatestReleaseDate":"2026-12-17","Memo":"two"}]`)
			}
			if strings.HasPrefix(mode, "other pending") {
				run(rejectUpcomingStore{ObjectStore: s}, []amazon.SearchHit{x}, storage.ErrWriteRejected)
			}
			got := run(s, nil, nil)
			if mode == "other pending with new row" && strings.Count(got, card.ASIN) != 1 {
				t.Fatal(got)
			}
			if mode == "manual title" && !strings.Contains(got, "Manual") || mode != "manual title" && !strings.Contains(got, "Old") {
				t.Fatal(got)
			}
		})
	}
}

func TestReturnedAuthorRowCanAdvanceAfterOtherRowsWereUpdated(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-19","Memo":"one"},
		{"Name":"A","LatestReleaseTitle":"X","LatestReleaseDate":"2026-12-24","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5","Memo":"two"},
		{"Name":"A","LatestReleaseTitle":"Other","LatestReleaseDate":"2026-12-17","Memo":"three"}]`)
	s.Seed(k.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"},{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-18"}]`)
	path := filepath.Join(t.TempDir(), "journal")
	x := sampleKindleHit()
	x.Title, x.Authors = "X", []string{"A"}
	y := x
	y.ASIN, y.Title = "B0KN1P7RV5", "Y"
	run := func(cards []amazon.SearchHit, detail amazon.SearchHit) string {
		t.Helper()
		c := confirmedHitCatalog(x)
		c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
		c.hits = map[string][]amazon.SearchHit{"kindle": cards, "books": {{Edition: detail.Edition, LinkedEdition: true}}}
		r, out := testRunner(s, k, c)
		r.journal = NewCandidateJournal(path)
		if err := r.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 {
			t.Fatal(err, out.messages)
		}
		return mustObject(t, s, k.Authors)
	}
	cardX, cardY := x, y
	cardX.ReleaseDate, cardY.ReleaseDate = "2026-12-27", "2026-12-23"
	if got := run([]amazon.SearchHit{cardY}, y); !strings.Contains(got, "Old") {
		t.Fatal(got)
	}
	y.ReleaseDate = "2026-12-25"
	run([]amazon.SearchHit{cardX, {Edition: y.Edition, LinkedEdition: true}}, x)
	if got := run(nil, y); strings.Contains(got, "Old") || strings.Count(got, y.ReleaseDate) != 3 {
		t.Fatal(got)
	}
}

func TestCorrectionPreservesManualReversalOfTwoCompletedReleases(t *testing.T) {
	for _, mode := range []string{"normal", "low price", "low price rollback"} {
		s, k := checkFixtures()
		x := sampleKindleHit()
		y, z := x, x
		y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-20"
		z.ASIN, z.Title, z.ReleaseDate = "B0LN1P7RV5", "Z", "2026-12-21"
		if mode == "normal" {
			s.Seed(k.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-20"},{"ASIN":"B0LN1P7RV5","ReleaseDate":"2026-12-21"}]`)
		} else {
			s.Seed(k.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-20"}]`)
		}
		p := t.TempDir() + "/journal"
		var manual string
		c := confirmedHitCatalog(z)
		c.hits = map[string][]amazon.SearchHit{"kindle": {x, y, {Edition: z.Edition, LinkedEdition: true}}}
		r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, c)
		r.catalog = catalogBeforeProduct{testCatalog: c, before: func(string) { manual = mustObject(t, s, k.Authors) }}
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !strings.Contains(mustObject(t, s, k.Authors), z.ASIN) || !strings.Contains(manual, y.ASIN) {
			t.Fatal(err)
		}
		if mode != "low price" {
			s.Seed(k.Authors, manual)
		}
		if mode == "normal" {
			x.ReleaseDate = "2026-12-22"
			c = confirmedHitCatalog(x)
		} else {
			price := 100
			z.PriceYen = &price
			y.ReleaseDate = "2026-12-22"
			if mode == "low price rollback" {
				y.ReleaseDate = "2026-12-19"
			}
			c = confirmedHitCatalog(x)
			c.products[z.ASIN] = confirmedHitCatalog(z).products[z.ASIN]
			c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
			c.hits = map[string][]amazon.SearchHit{"kindle": {{Edition: y.Edition, LinkedEdition: true}}}
		}
		r, _ = testRunner(s, k, c)
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
		wantDate := "2026-12-20"
		if mode == "low price" {
			wantDate = "2026-12-22"
		}
		if got := mustObject(t, s, k.Authors); !strings.Contains(got, y.ASIN) || !strings.Contains(got, wantDate) {
			t.Error(got)
		}
	}
}

func TestNotifiedBookCanAdvanceAnotherReturnedAuthorRow(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseDate":"2026-12-17","Extra":"keep"},{"Name":"A","LatestReleaseDate":"2026-12-19","Memo":"retain"}]`)
	store.Seed(keys.Notified, `[{"ASIN":"B0KN1P7RV5","ReleaseDate":"2026-12-18"}]`)
	x := sampleKindleHit()
	x.Authors = []string{"A"}
	y := x
	y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-18"
	path := filepath.Join(t.TempDir(), "journal")
	for i, date := range []string{"2026-12-16", "2026-12-20", "2026-12-18", "2026-12-18"} {
		x.ReleaseDate = date
		c := confirmedHitCatalog(x)
		var source storage.ObjectStore = rejectUpcomingStore{ObjectStore: store}
		switch i {
		case 0:
			c.hits = map[string][]amazon.SearchHit{"kindle": {x, y}}
		case 2:
			y.ReleaseDate = "2026-12-21"
			c.hits = map[string][]amazon.SearchHit{"kindle": {y}}
		case 3:
			source = store
		}
		runner, _ := testRunner(source, keys, c)
		runner.journal = NewCandidateJournal(path)
		err := runner.Run(t.Context(), NewRelease)
		if i < 3 && !errors.Is(err, storage.ErrWriteRejected) || i == 3 && err != nil {
			t.Fatal(err)
		}
		authors := mustObject(t, store, keys.Authors)
		if !strings.Contains(authors, "keep") || !strings.Contains(authors, "retain") ||
			i == 0 && (!strings.Contains(authors, y.ASIN) || !strings.Contains(authors, "2026-12-19")) ||
			i == 1 && !strings.Contains(authors, x.ASIN) ||
			i >= 2 && (!strings.Contains(authors, y.ReleaseDate) || strings.Contains(authors, "2026-12-19")) {
			t.Fatal(i, authors)
		}
	}
}

func TestRestoredContributorDoesNotBlockAnotherReleaseCorrection(t *testing.T) {
	for _, mode := range []string{"first", "last", "manual"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseDate":"2026-12-19","LatestReleaseTitle":"Old","Memo":"keep"},{"Name":"B"}]`)
			path := filepath.Join(t.TempDir(), "journal")
			x := sampleKindleHit()
			x.Title, x.Authors, x.ReleaseDate = "X", []string{"A"}, "2026-12-20"
			y := x
			y.ASIN, y.Title = "B0KN1P7RV5", "Y"
			if mode != "first" {
				x.ASIN, y.ASIN = y.ASIN, x.ASIN
			}
			for i, date := range []string{"", "2026-12-21", "2026-12-18", "2026-12-22"} {
				if i > 0 {
					x.Authors = []string{"B"}
				}
				y.ReleaseDate = date
				c := confirmedHitCatalog(x)
				switch i {
				case 0:
					c.authorHits = map[string]map[string][]amazon.SearchHit{"A": {"kindle": {x}}}
				case 1:
					c.authorHits = map[string]map[string][]amazon.SearchHit{"A": {"kindle": {y}}}
				default:
					c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
				}
				var source storage.ObjectStore = rejectUpcomingStore{ObjectStore: store}
				if i == 3 {
					source = store
					if mode == "manual" {
						store.Seed(keys.Authors, strings.ReplaceAll(mustObject(t, store, keys.Authors), "keep", "edited"))
					}
				}
				runner, _ := testRunner(source, keys, c)
				runner.journal = NewCandidateJournal(path)
				err := runner.Run(t.Context(), NewRelease)
				if i < 3 && !errors.Is(err, storage.ErrWriteRejected) || i == 3 && err != nil {
					t.Fatal(err)
				}
				authors := mustObject(t, store, keys.Authors)
				if i == 0 && !strings.Contains(authors, x.ASIN) || i == 1 && !strings.Contains(authors, y.ASIN) || i == 2 && !strings.Contains(authors, "Old") {
					t.Fatal(i, authors)
				}
				if i == 3 && (strings.Contains(authors, date) != (mode != "manual") || strings.Contains(authors, "edited") != (mode == "manual")) {
					t.Fatal(authors)
				}
			}
		})
	}
}

func TestPendingReleaseRespectsManualRollbackAfterAnotherWorkReturned(t *testing.T) {
	for _, notified := range []bool{false, true} {
		store, keys := checkFixtures()
		const old = `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-19","Memo":"keep"}]`
		store.Seed(keys.Authors, old)
		path := filepath.Join(t.TempDir(), "journal")
		x := sampleKindleHit()
		x.Authors, x.ReleaseDate = []string{"A"}, "2026-12-20"
		y := x
		y.ASIN, y.Title, y.ReleaseDate = "B0KN1P7RV5", "Y", "2026-12-18"
		c := confirmedHitCatalog(x)
		c.hits = map[string][]amazon.SearchHit{"kindle": {x, y}}
		first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, c)
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
			t.Fatal(err)
		}
		x.ReleaseDate, y.ReleaseDate = "2026-12-18", "2026-12-21"
		c = confirmedHitCatalog(x)
		c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
		key := keys.Upcoming
		if notified {
			key = keys.Notified
			store.Seed(keys.Upcoming, `[{"ASIN":"B0KN1P7RV5","Title":"Y","ReleaseDate":"2026-12-21","CurrentPrice":773}]`)
		}
		second, _ := testRunner(rejectedCandidateStore{ObjectStore: store, key: key, asin: y.ASIN}, keys, c)
		second.journal = NewCandidateJournal(path)
		if err := second.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrPreconditionFailed) || len(second.journal.state.Pending) != 1 || !strings.Contains(mustObject(t, store, keys.Authors), y.ASIN) {
			t.Fatal(err, second.journal.state.Pending, mustObject(t, store, keys.Authors))
		}
		store.Seed(keys.Authors, old)
		last, _ := testRunner(store, keys, c)
		last.journal = NewCandidateJournal(path)
		if err := last.Run(t.Context(), NewRelease); err != nil || !strings.Contains(mustObject(t, store, keys.Authors), "Old") {
			t.Fatal(err, mustObject(t, store, keys.Authors))
		}
	}
}

func TestReleaseCanAdvanceAfterReturningToAnEarlierDate(t *testing.T) {
	s, k := checkFixtures()
	x := sampleKindleHit()
	p := t.TempDir() + "/j"
	for i, date := range []string{"2026-12-18", "2026-12-19", "2026-12-18", "2026-12-21"} {
		x.ReleaseDate = date
		c := confirmedHitCatalog(x)
		if i == 0 {
			c.hits = map[string][]amazon.SearchHit{"kindle": {x}}
		}
		var st storage.ObjectStore = rejectUpcomingStore{ObjectStore: s}
		if i == 3 {
			st = s
		}
		r, _ := testRunner(st, k, c)
		r.journal = NewCandidateJournal(p)
		err := r.Run(t.Context(), NewRelease)
		if i < 3 && !errors.Is(err, storage.ErrWriteRejected) || i == 3 && err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(mustObject(t, s, k.Authors), date) {
			t.Errorf("missing %s, upcoming %s", date, mustObject(t, s, k.Upcoming))
		}
	}
}

func TestCoauthorObservationFollowsBothRestorationsRegardlessOfASINOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		s, k := checkFixtures()
		s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"}]`)
		y, z, x := sampleKindleHit(), sampleKindleHit(), sampleKindleHit()
		y.Authors, y.Title, y.ReleaseDate = []string{"A"}, "Y", "2026-12-19"
		z.ASIN, z.Authors, z.Title, z.ReleaseDate = "B0JN1P7RV5", y.Authors, "Z", "2026-12-20"
		x.ASIN, x.Title, x.Authors = "B0KN1P7RV5", "X", []string{"A", "B"}
		if reverse {
			y.ASIN, z.ASIN = z.ASIN, y.ASIN
		}
		p := t.TempDir() + "/j"
		r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"A": {"kindle": {y, z, x}}}})
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || len(r.journal.state.Pending) != 3 {
			t.Fatal(err)
		}
		y.Authors = []string{"C"}
		z.Authors = y.Authors
		x.ReleaseDate = "2026-12-21"
		c := confirmedHitCatalog(y)
		c.products[x.ASIN] = confirmedHitCatalog(x).products[x.ASIN]
		c.products[z.ASIN] = confirmedHitCatalog(z).products[z.ASIN]
		r, _ = testRunner(s, k, c)
		r.journal = NewCandidateJournal(p)
		if err := r.Run(t.Context(), NewRelease); err != nil || len(r.journal.state.Pending) > 0 {
			t.Fatal(err)
		}
		if strings.Count(mustObject(t, s, k.Authors), x.ReleaseDate) != 2 {
			t.Errorf("A and B must have X21, reverse=%v", reverse)
		}
	}
}

func TestRepeatedReleaseCorrectionAllowsRejectedWorkToBeRestored(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"}]`)
	x, y := sampleKindleHit(), sampleKindleHit()
	x.ASIN, x.Title, x.Authors = "B0HN1P7RV5", "X", []string{"A"}
	y.Title, y.ReleaseDate, y.ASIN, y.Authors = "Y", "2026-12-20", "B0JN1P7RV5", x.Authors
	path := t.TempDir() + "/candidates.json"
	step := func(s storage.ObjectStore, c testCatalog, fail bool) {
		r, _ := testRunner(s, keys, c)
		r.journal = NewCandidateJournal(path)
		err := r.Run(t.Context(), NewRelease)
		if fail && !errors.Is(err, storage.ErrWriteRejected) || !fail && err != nil {
			t.Fatal(err)
		}
	}
	rej := rejectUpcomingStore{ObjectStore: store}
	step(rej, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}}, true)
	x.ReleaseDate = "2026-12-21"
	c := confirmedHitCatalog(x)
	c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	step(rej, c, true)
	x.ReleaseDate = "2026-12-18"
	y.Authors = []string{"B"}
	c = confirmedHitCatalog(x)
	c.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	step(store, c, false)
	rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
	if err != nil || len(rows) != 2 || rows[1].Author.Name != "A" || rows[1].Author.LatestReleaseTitle != "X" || rows[1].Author.LatestReleaseDate.Day() != 18 {
		t.Errorf("authors=%+v", rows)
	}
}

func TestPendingProductDetailsAdvanceAuthorAfterAnotherWorkWasWritten(t *testing.T) {
	store, keys := checkFixtures()
	x, y := sampleKindleHit(), sampleKindleHit()
	x.Title, x.ReleaseDate = "作品X", "2026-12-18"
	y.ASIN, y.Title, y.ReleaseDate = "B0JN1P7RV5", "作品Y", "2026-12-20"
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys,
		testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
		len(first.journal.state.Pending) != 2 || !strings.Contains(mustObject(t, store, keys.Authors), y.ASIN) {
		t.Fatalf("first error=%v pending=%d authors=%s", err, len(first.journal.state.Pending), mustObject(t, store, keys.Authors))
	}
	x.ReleaseDate = "2026-12-21"
	catalog := confirmedHitCatalog(x)
	catalog.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 2 {
		t.Fatalf("restart error=%v notifications=%v", err, out.messages)
	}
	authors, err := restarted.authors.Authors(t.Context())
	if err != nil || len(authors) != 1 || authors[0].LatestReleaseTitle != x.Title ||
		authors[0].LatestReleaseDate.Format(time.DateOnly) != x.ReleaseDate {
		t.Fatalf("fresh pending release was skipped: %+v, %v", authors, err)
	}
}

func TestPendingProductDetailsUseCompletedWorkAfterAnotherRestart(t *testing.T) {
	for _, copyBeforeCorrection := range []bool{false, true} {
		store, keys := checkFixtures()
		x, y := sampleKindleHit(), sampleKindleHit()
		x.ASIN, x.Title = "B0JN1P7RV5", "作品X"
		y.Title, y.ReleaseDate = "作品Y", "2026-12-20"
		path := filepath.Join(t.TempDir(), "candidates.json")
		first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys,
			testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}})
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || len(first.journal.state.Pending) != 2 {
			t.Fatalf("setup did not leave both candidates pending: %v", err)
		}
		if copyBeforeCorrection {
			rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if err != nil || len(rows) != 1 {
				t.Fatalf("unexpected authors: %+v, %v", rows, err)
			}
			body, err := storage.EncodeAuthors(append(rows, rows[0]))
			if err != nil {
				t.Fatal(err)
			}
			store.Seed(keys.Authors, string(body))
			y.ReleaseDate = "2026-12-22"
		}
		second, out := testRunner(store, keys, confirmedHitCatalog(y))
		second.journal = NewCandidateJournal(path)
		if err := second.Run(t.Context(), NewRelease); err == nil || !strings.Contains(err.Error(), x.ASIN) ||
			len(out.messages) != 1 || !second.journal.state.Seen[y.ASIN] || len(second.journal.state.Pending) != 1 {
			t.Fatalf("Y did not complete while X was unavailable: %v, %v", err, out.messages)
		}
		x.ReleaseDate = "2026-12-21"
		restarted, out := testRunner(store, keys, confirmedHitCatalog(x))
		restarted.journal = NewCandidateJournal(path)
		if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
			t.Fatalf("X did not complete after restart: %v, %v", err, out.messages)
		}
		authors, err := restarted.authors.Authors(t.Context())
		if copyBeforeCorrection {
			if err != nil || len(authors) != 2 || authors[0].LatestReleaseDate.Format(time.DateOnly) != y.ReleaseDate ||
				authors[1].LatestReleaseDate.Format(time.DateOnly) != "2026-12-20" {
				t.Fatalf("manual copy was changed: %+v, %v", authors, err)
			}
			continue
		}
		if err != nil || len(authors) != 1 || authors[0].LatestReleaseTitle != x.Title ||
			authors[0].LatestReleaseDate.Format(time.DateOnly) != x.ReleaseDate || len(restarted.journal.state.CompletedAuthorWrites) != 0 {
			t.Fatalf("pending work did not supersede Y or release its history: %+v, %v", authors, err)
		}
	}
}

func TestReleaseCorrectionSkipsRejectedPreviousAuthorWork(t *testing.T) {
	store, keys := checkFixtures()
	x, y := sampleKindleHit(), sampleKindleHit()
	store.Seed(keys.Authors, `[{"Name":"篠浦知螺","LatestReleaseTitle":"旧作","LatestReleaseDate":"2026-12-01"}]`)
	x.Title, y.Title, y.ASIN, y.ReleaseDate = "X", "Y", "B0JN1P7RV5", "2026-12-20"
	path := filepath.Join(t.TempDir(), "candidates.json")
	reject := rejectUpcomingStore{ObjectStore: store}
	first, _ := testRunner(reject, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x, y}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatal(err)
	}
	x.ReleaseDate, y.Authors = "2026-12-21", []string{"別の著者"}
	catalog := confirmedHitCatalog(x)
	catalog.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
	second, _ := testRunner(reject, keys, catalog)
	second.journal = NewCandidateJournal(path)
	if err := second.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || len(second.journal.state.Pending) != 1 {
		t.Fatalf("expected only X to remain pending: %v", err)
	}
	x.ReleaseDate = "2026-12-18"
	last, _ := testRunner(reject, keys, confirmedHitCatalog(x))
	last.journal = NewCandidateJournal(path)
	if err := last.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !strings.Contains(mustObject(t, store, keys.Authors), x.ReleaseDate) {
		t.Fatalf("denied Y replaced corrected X: %v, %s", err, mustObject(t, store, keys.Authors))
	}
	x.Authors = y.Authors
	denied, _ := testRunner(store, keys, confirmedHitCatalog(x))
	denied.journal = NewCandidateJournal(path)
	if err := denied.Run(t.Context(), NewRelease); err != nil || !strings.Contains(mustObject(t, store, keys.Authors), "旧作") {
		t.Fatalf("original work was lost: %v, %s", err, mustObject(t, store, keys.Authors))
	}
}

func TestAuthorCorrectionDistinguishesOriginalFromManualRollback(t *testing.T) {
	for _, manual := range []bool{false, true} {
		store, keys := checkFixtures()
		store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"X","LatestReleaseDate":"2026-12-20","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5"},{"Name":"B"}]`)
		path := filepath.Join(t.TempDir(), "candidates.json")
		x := sampleKindleHit()
		x.Title = "X"
		run := func(author, date string, target storage.ObjectStore, wantErr error) string {
			t.Helper()
			x.Authors, x.ReleaseDate = []string{author}, date
			c := confirmedHitCatalog(x)
			c.authorHits = map[string]map[string][]amazon.SearchHit{author: {"kindle": {x}}}
			r, _ := testRunner(target, keys, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); !errors.Is(err, wantErr) {
				t.Fatalf("%s %s: %v", author, date, err)
			}
			return mustObject(t, store, keys.Authors)
		}
		reject := rejectUpcomingStore{ObjectStore: store}
		run("A", "2026-12-20", reject, storage.ErrWriteRejected)
		intermediate := run("A", "2026-12-25", reject, storage.ErrWriteRejected)
		run("A", "2026-12-26", reject, storage.ErrWriteRejected)
		run("B", "2026-12-26", reject, storage.ErrWriteRejected)
		want := "2026-12-18"
		if manual {
			store.Seed(keys.Authors, intermediate)
			want = "2026-12-25"
		}
		got := run("A", "2026-12-18", store, nil)
		rows, err := storage.DecodeAuthors([]byte(got))
		if err != nil || !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
			return row.Author.Name == "A" && row.Author.LatestReleaseDate.Format(time.DateOnly) == want
		}) {
			t.Fatalf("manual=%t want %s, got %s", manual, want, got)
		}
	}
}

func TestReaffirmedAuthorCanCorrectSameBookAfterUnappliedRestore(t *testing.T) {
	for _, mode := range []string{"single", "other pending", "observed before update"} {
		store, keys := checkFixtures()
		store.Seed(keys.Authors, `[{"Name":"作者A","LatestReleaseTitle":"初期題名","LatestReleaseDate":"2026-12-20","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5"},{"Name":"作者B"},{"Name":"作者C"}]`)
		path := filepath.Join(t.TempDir(), "candidates.json")
		reject := rejectUpcomingStore{ObjectStore: store}
		x := sampleKindleHit()
		x.Authors, x.ReleaseDate = []string{"作者A"}, "2026-12-25"
		hits := map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {x}}}
		c := sampleKindleHit()
		c.ASIN, c.Authors, c.Title = "B0AN1P7RV5", []string{"作者C"}, "別著者の本"
		if mode == "other pending" {
			hits["作者C"] = map[string][]amazon.SearchHit{"kindle": {c}}
		}
		confirmed := func() testCatalog {
			catalog := confirmedHitCatalog(x)
			catalog.products[c.ASIN] = confirmedHitCatalog(c).products[c.ASIN]
			return catalog
		}
		if mode == "observed before update" {
			x.Title = "初期題名"
			initial := x
			initial.ReleaseDate = "2026-12-20"
			observer, _ := testRunner(reject, keys, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {initial}}}})
			observer.journal = NewCandidateJournal(path)
			if err := observer.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			hits = nil
		}
		catalog := confirmed()
		catalog.authorHits = hits
		first, _ := testRunner(reject, keys, catalog)
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
			t.Fatal(err)
		}
		x.Authors = []string{"作者B"}
		second, _ := testRunner(&failPutOnce{ObjectStore: reject, key: keys.Authors, cause: context.DeadlineExceeded}, keys, confirmed())
		second.journal = NewCandidateJournal(path)
		if err := second.Run(t.Context(), NewRelease); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		x.Authors, x.Title, x.ReleaseDate = []string{"作者A"}, "訂正後", "2026-12-18"
		last, _ := testRunner(store, keys, confirmed())
		last.journal = NewCandidateJournal(path)
		if err := last.Run(t.Context(), NewRelease); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{keys.Upcoming, keys.Notified, keys.Authors} {
			got := mustObject(t, store, key)
			if !strings.Contains(got, x.Title) || !strings.Contains(got, x.ReleaseDate) {
				t.Fatalf("%s missing correction: %s", key, got)
			}
		}
	}
}

func TestAmbiguousAuthorRestoreIsNotRepeatedBeforeAnotherUpdate(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"}]`)
	path := filepath.Join(t.TempDir(), "test.json")
	x, y := sampleKindleHit(), sampleKindleHit()
	x.Authors, x.Title = []string{"A"}, "X"
	y.Authors, y.Title, y.ReleaseDate, y.ASIN = []string{"B"}, "Y", "2026-12-20", "B0JN1P7RV5"
	first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {x}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); err == nil {
		t.Fatal("expected rejected")
	}
	x.Authors = []string{"B"}
	c := confirmedHitCatalog(x)
	c.hits = map[string][]amazon.SearchHit{"kindle": {y}}
	failed := &failPutOnce{ObjectStore: store, key: keys.Authors, cause: context.DeadlineExceeded}
	second, _ := testRunner(failed, keys, c)
	second.journal = NewCandidateJournal(path)
	err := second.Run(t.Context(), NewRelease)
	if err == nil || !failed.failed || !second.journal.state.Seen[y.ASIN] {
		t.Fatal("expected interrupted restore and successful B", err)
	}
	third, _ := testRunner(store, keys, confirmedHitCatalog(x))
	third.journal = NewCandidateJournal(path)
	if err := third.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	got := mustObject(t, store, keys.Authors)
	if strings.Contains(got, "Old") || !strings.Contains(got, "X") || !strings.Contains(got, "Y") {
		t.Errorf("ambiguous restore was repeated or blocked B, pending=%d got %s", len(third.journal.state.Pending), got)
	}
}

func TestAmbiguousAuthorRestorePreservesUnversionedManualReupload(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A","LatestReleaseTitle":"元の最新作","LatestReleaseDate":"2026-12-01"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者A"}
	path := filepath.Join(t.TempDir(), "candidates.json")
	unversioned := etagOnlyStore{ObjectStore: store}
	reject := rejectUpcomingStore{ObjectStore: unversioned}
	first, _ := testRunner(reject, keys, testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {hit}}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatal(err)
	}
	manual := mustObject(t, store, keys.Authors)
	hit.Authors = []string{"作者B"}
	second, _ := testRunner(&storeLosingPutResponse{ObjectStore: reject, key: keys.Authors}, keys, confirmedHitCatalog(hit))
	second.journal = NewCandidateJournal(path)
	if err := second.Run(t.Context(), NewRelease); err == nil || !strings.Contains(err.Error(), "write response lost") ||
		!strings.Contains(mustObject(t, store, keys.Authors), "元の最新作") {
		t.Fatalf("restore did not commit before its response was lost: %v", err)
	}
	store.Seed(keys.Authors, manual)
	restarted, _ := testRunner(unversioned, keys, confirmedHitCatalog(hit))
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
	if err != nil || !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
		return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == hit.Title
	}) {
		t.Fatalf("manual reupload was overwritten: %+v, %v", rows, err)
	}
}

func TestAuthorRestoreKeepsPredecessorHistoryAcrossSplit(t *testing.T) {
	for _, order := range []string{"successor first", "predecessor first", "affirm predecessor", "correct predecessor", "successor response lost",
		"affirm with manual copies", "move predecessor earlier", "reaffirm successor", "reject both twice",
		"reaffirm successor with manual copies", "older candidate between denials", "identical restored rows",
		"lost restore followed by manual copy", "failed receipt followed by manual copy", "retry restore before manual copy",
		"retry rejected before manual edit", "lost restore before unrelated edit", "failed receipt before unrelated edit",
		"competing restore", "unversioned lost response", "interrupted confirmation", "delayed restore", "manual edit after unchanged read",
		"delayed restore during another update", "manual edit during another update",
		"correct identical restored rows", "deny after correcting copied rows", "advance corrected rows once",
		"restore equal previous rows", "deny after second correction with copy"} {
		t.Run(order, func(t *testing.T) {
			reverse := order == "predecessor first"
			store, keys := checkFixtures()
			x, y := sampleKindleHit(), sampleKindleHit()
			y.ASIN = "B0JN1P7RV5"
			if reverse {
				x.ASIN, y.ASIN = y.ASIN, x.ASIN
			}
			x.Title, x.Authors = "X", []string{"作者A"}
			y.Title, y.ReleaseDate, y.Authors = "Y", "2026-12-20", x.Authors
			extraRows := ""
			equalOrigins := order == "restore equal previous rows"
			correctMultiple := order == "correct identical restored rows" || order == "deny after correcting copied rows" ||
				order == "advance corrected rows once" || equalOrigins || order == "deny after second correction with copy"
			multipleOrigins := order == "identical restored rows" || correctMultiple
			if multipleOrigins {
				extraRows = `{"Name":"作者A","LatestReleaseTitle":"旧作一","LatestReleaseDate":"2026-12-19","OtherMemo":"same"},
				{"Name":"作者A","LatestReleaseTitle":"旧作二","LatestReleaseDate":"2026-12-19T12:00:00Z","OtherMemo":"same"},`
			}
			if equalOrigins {
				extraRows = `{"Name":"作者A","LatestReleaseTitle":"旧作一","LatestReleaseDate":"2026-12-19","OtherMemo":"same"},`
			}
			store.Seed(keys.Authors, `[
				{"Name":"作者A","LatestReleaseTitle":"元の最新作","LatestReleaseDate":"2026-12-01","OwnedMemo":"keep"},
				`+extraRows+`
				{"Name":"作者A","LatestReleaseTitle":"Y","LatestReleaseDate":"2026-12-20","LatestReleaseURL":"https://www.amazon.co.jp/dp/`+y.ASIN+`","ManualMemo":"keep"},
				{"Name":"作者B"}]`)
			path := filepath.Join(t.TempDir(), "candidates.json")
			reject := rejectUpcomingStore{ObjectStore: store}
			hits := []amazon.SearchHit{x, y}
			if equalOrigins {
				hits = []amazon.SearchHit{x}
			}
			first, _ := testRunner(reject, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": hits}})
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			if equalOrigins {
				rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
				if err != nil {
					t.Fatal(err)
				}
				index := slices.IndexFunc(rows, func(row storage.AuthorRecord) bool { return row.Author.LatestReleaseTitle == "旧作一" })
				if index < 0 {
					t.Fatalf("missing original row to duplicate: %+v", rows)
				}
				body, err := storage.EncodeAuthors(append(rows, rows[index]))
				if err != nil {
					t.Fatal(err)
				}
				store.Seed(keys.Authors, string(body))
				onlyY, _ := testRunner(reject, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {y}}})
				onlyY.journal = NewCandidateJournal(path)
				if err := onlyY.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
					t.Fatal(err)
				}
			}
			if records, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors))); err != nil || len(records) != 2 {
				t.Fatalf("Y did not merge the compatible rows: %+v error=%v", records, err)
			}
			x.ReleaseDate = "2026-12-21"
			verify := confirmedHitCatalog(x)
			verify.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
			second, _ := testRunner(reject, keys, verify)
			second.journal = NewCandidateJournal(path)
			if err := second.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			authors := mustObject(t, store, keys.Authors)
			if !strings.Contains(authors, `"LatestReleaseTitle": "X"`) || !strings.Contains(authors, `"LatestReleaseTitle": "Y"`) {
				t.Fatalf("advancing X did not preserve manual Y: %s", authors)
			}
			x.Authors = []string{"作者B"}
			denial := confirmedHitCatalog(x)
			if reverse {
				rejectedY := y
				rejectedY.Authors = x.Authors
				denial = confirmedHitCatalog(rejectedY)
			}
			if order == "affirm predecessor" {
				denial.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
			}
			var failing storage.ObjectStore = reject
			unappliedRestore := errors.New("unapplied restore response unavailable")
			if order == "retry restore before manual copy" || order == "retry rejected before manual edit" {
				unappliedRestore = storage.ErrWriteRejected
				failing = &failPutOnce{ObjectStore: reject, key: keys.Authors, cause: unappliedRestore}
			}
			var proposed string
			if order == "retry rejected before manual edit" {
				failing = &storeBeforePut{ObjectStore: failing, key: keys.Authors, run: func() {}, when: func(body []byte) bool { proposed = string(body); return true }}
			}
			wroteRestore := false
			if order == "failed receipt followed by manual copy" || order == "failed receipt before unrelated edit" {
				failing = &storeBeforePut{ObjectStore: reject, key: keys.Authors, run: func() { wroteRestore = true }}
			}
			z := sampleKindleHit()
			z.ASIN, z.Title, z.ReleaseDate, z.Authors = "B0ZZZZZZZZ", "別作品Z", "2026-12-25", x.Authors
			if order == "successor response lost" || order == "lost restore followed by manual copy" || order == "lost restore before unrelated edit" {
				failing = &storeLosingPutResponse{ObjectStore: reject, key: keys.Authors}
			}
			var delayed *delayedAuthorRestore
			switch order {
			case "delayed restore", "manual edit after unchanged read", "delayed restore during another update", "manual edit during another update":
				delayed = &delayedAuthorRestore{ObjectStore: reject}
				failing = delayed
			case "competing restore":
				failing = &storeBeforePut{ObjectStore: &failPutOnce{ObjectStore: reject, key: keys.Authors, cause: unappliedRestore}, key: keys.Authors, when: func(body []byte) bool { store.Seed(keys.Authors, string(body)); return true }, run: func() {}}
			case "unversioned lost response":
				failing = &storeLosingPutResponse{ObjectStore: etagOnlyStore{ObjectStore: reject}, key: keys.Authors}
			case "interrupted confirmation":
				read := &readFailureAfterConflict{ObjectStore: reject, key: keys.Authors}
				failing = &storeBeforePut{ObjectStore: &storeLosingPutResponse{ObjectStore: read, key: keys.Authors}, key: keys.Authors, run: func() { read.conflict = true }}
			}
			if order == "successor response lost" {
				denial.authorHits = map[string]map[string][]amazon.SearchHit{"作者B": {"kindle": {z}}}
			}
			third, _ := testRunner(failing, keys, denial)
			third.journal = NewCandidateJournal(path)
			ackErr := errors.New("restore acknowledgement unavailable")
			if order == "failed receipt followed by manual copy" || order == "failed receipt before unrelated edit" {
				third.journal.rename = func(from, to string) error {
					if wroteRestore && to == path {
						return ackErr
					}
					return os.Rename(from, to)
				}
			}
			err := third.Run(t.Context(), NewRelease)
			switch order {
			case "delayed restore", "manual edit after unchanged read", "delayed restore during another update", "manual edit during another update":
				_, found := third.journal.state.RestoreAttempts[delayed.options.RestoreID]
				if !errors.Is(err, context.DeadlineExceeded) || !found {
					t.Fatalf("lost pending restore after unchanged read: %v", err)
				}
				if strings.HasSuffix(order, "during another update") {
					break
				}
				if order == "delayed restore" {
					if err := store.Put(t.Context(), keys.Authors, delayed.body, delayed.options); err != nil {
						t.Fatal(err)
					}
				} else {
					store.Seed(keys.Authors, string(delayed.body))
				}
			case "competing restore":
				if !errors.Is(err, unappliedRestore) {
					t.Fatal(err)
				}
			case "interrupted confirmation":
				if !errors.Is(err, context.DeadlineExceeded) || len(third.journal.state.RestoreAttempts) == 0 {
					t.Fatalf("missing pending restore: %v", err)
				}
			case "successor response lost", "lost restore followed by manual copy", "lost restore before unrelated edit", "unversioned lost response":
				if err == nil || !strings.Contains(err.Error(), "write response lost") {
					t.Fatalf("restore response was not lost: %v", err)
				}
				if order == "successor response lost" && len(third.journal.state.Pending[z.ASIN].AuthorReleaseWrites["作者B"]) == 0 {
					t.Fatal("unrelated author update was not recorded after the lost response")
				}
			case "failed receipt followed by manual copy", "failed receipt before unrelated edit":
				if !errors.Is(err, ackErr) {
					t.Fatalf("restore acknowledgement was not interrupted: %v", err)
				}
			case "retry rejected before manual edit":
				if !errors.Is(err, unappliedRestore) || proposed == "" {
					t.Fatal(err)
				}
				rejected := &failPutOnce{ObjectStore: reject, key: keys.Authors}
				retry, _ := testRunner(rejected, keys, denial)
				retry.journal = NewCandidateJournal(path)
				if err := retry.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || !rejected.failed {
					t.Fatal(err)
				}
				store.Seed(keys.Authors, proposed)
			case "retry restore before manual copy":
				if !errors.Is(err, unappliedRestore) {
					t.Fatalf("first restore was not interrupted: %v", err)
				}
				retry, _ := testRunner(reject, keys, denial)
				retry.journal = NewCandidateJournal(path)
				if err := retry.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
					len(retry.journal.state.AuthorRestoreAliases["作者A"]) != 1 {
					t.Fatalf("restore retry did not reuse its prepared receipt: %v", err)
				}
			default:
				if !errors.Is(err, storage.ErrWriteRejected) {
					t.Fatalf("Upcoming write was not rejected: %v", err)
				}
			}
			if strings.HasSuffix(order, "before unrelated edit") {
				body := mustObject(t, store, keys.Authors)
				edited := strings.Replace(body, `"ManualMemo": "keep"`, `"ManualMemo": "edited"`, 1)
				if edited == body {
					t.Fatal(body)
				}
				store.Seed(keys.Authors, edited)
			}
			copyAfterRestore := order == "lost restore followed by manual copy" || order == "failed receipt followed by manual copy" ||
				order == "retry restore before manual copy"
			if copyAfterRestore || order == "affirm with manual copies" || order == "reaffirm successor with manual copies" {
				rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
				if err != nil {
					t.Fatal(err)
				}
				index := slices.IndexFunc(rows, func(row storage.AuthorRecord) bool { return row.Extra["OwnedMemo"] != nil })
				if index < 0 {
					t.Fatal("missing restored owned row")
				}
				manualCopy := rows[index]
				if manualCopy.Author.LatestReleaseTitle != y.Title {
					t.Fatalf("owned row was not restored before copying: %+v", manualCopy)
				}
				rows = append(rows, manualCopy)
				if !copyAfterRestore {
					rows = append(rows, manualCopy)
				}
				body, err := storage.EncodeAuthors(rows)
				if err != nil {
					t.Fatal(err)
				}
				store.Seed(keys.Authors, string(body))
			}
			if order == "older candidate between denials" {
				z.ReleaseDate, z.Authors = "2026-12-19", y.Authors
				older := confirmedHitCatalog(x)
				older.authorHits = map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {z}}}
				fourth, _ := testRunner(reject, keys, older)
				fourth.journal = NewCandidateJournal(path)
				if err := fourth.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
					len(fourth.journal.state.Pending[z.ASIN].AuthorReleaseWrites["作者A"]) != 0 {
					t.Fatalf("older candidate unexpectedly advanced the author: %v", err)
				}
				z.Authors = x.Authors
			}
			copySplitRow := func(title string) {
				t.Helper()
				rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
				if err != nil {
					t.Fatal(err)
				}
				index := slices.IndexFunc(rows, func(row storage.AuthorRecord) bool {
					return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == title && string(row.Extra["OtherMemo"]) == `"same"`
				})
				if index < 0 {
					t.Fatalf("missing %s to copy: %+v", title, rows)
				}
				body, err := storage.EncodeAuthors(append(rows, rows[index]))
				if err != nil {
					t.Fatal(err)
				}
				store.Seed(keys.Authors, string(body))
			}
			if correctMultiple {
				if order == "deny after correcting copied rows" {
					copySplitRow(y.Title)
				}
				corrected := y
				corrected.Title, corrected.ReleaseDate = "訂正されたY", "2026-12-22"
				products := confirmedHitCatalog(x)
				products.products[y.ASIN] = confirmedHitCatalog(corrected).products[y.ASIN]
				fourth, _ := testRunner(reject, keys, products)
				fourth.journal = NewCandidateJournal(path)
				if err := fourth.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
					t.Fatal(err)
				}
				rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
				var correctedRows int
				for _, row := range rows {
					if row.Author.Name == "作者A" && string(row.Extra["OtherMemo"]) == `"same"` && row.Author.LatestReleaseTitle == corrected.Title {
						correctedRows++
					}
				}
				if err != nil || correctedRows != 2 {
					t.Fatalf("not all owned occurrences were corrected: %+v, %v", rows, err)
				}
				if order == "deny after second correction with copy" {
					copySplitRow(corrected.Title)
					corrected.Title, corrected.ReleaseDate = "再訂正されたY", "2026-12-23"
					products.products[y.ASIN] = confirmedHitCatalog(corrected).products[y.ASIN]
					fifth, _ := testRunner(reject, keys, products)
					fifth.journal = NewCandidateJournal(path)
					if err := fifth.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
						t.Fatal(err)
					}
				}
				if order == "advance corrected rows once" {
					copySplitRow(corrected.Title)
					z.Authors = y.Authors
					products.authorHits = map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {z}}}
					advance, _ := testRunner(reject, keys, products)
					advance.journal = NewCandidateJournal(path)
					if err := advance.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
						len(advance.journal.state.Pending[z.ASIN].AuthorReleaseWrites["作者A"]) == 0 {
						t.Fatalf("newer work did not update the author: %v", err)
					}
					rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
					if err != nil || !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
						return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == corrected.Title && string(row.Extra["OtherMemo"]) == `"same"`
					}) {
						t.Fatalf("newer work overwrote the manual copy: %+v, %v", rows, err)
					}
					return
				}
			}
			if order == "reject both twice" {
				rejectedY := y
				rejectedY.Authors = x.Authors
				denial.products[y.ASIN] = confirmedHitCatalog(rejectedY).products[y.ASIN]
				fourth, _ := testRunner(reject, keys, denial)
				fourth.journal = NewCandidateJournal(path)
				if err := fourth.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
					!strings.Contains(mustObject(t, store, keys.Authors), "元の最新作") {
					t.Fatalf("first denial failed: %v", err)
				}
				originalX := x
				originalX.ReleaseDate, originalX.Authors = "2026-12-18", y.Authors
				reaffirmed := confirmedHitCatalog(originalX)
				reaffirmed.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
				fifth, _ := testRunner(reject, keys, reaffirmed)
				fifth.journal = NewCandidateJournal(path)
				if err := fifth.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
					len(fifth.journal.state.AuthorRestoreAliases["作者A"]) != 0 ||
					strings.Contains(mustObject(t, store, keys.Authors), "元の最新作") {
					t.Fatalf("reaffirmation did not replace the prior split receipt: %v", err)
				}
			}
			wantTitle := "元の最新作"
			if order == "retry rejected before manual edit" || order == "competing restore" || order == "manual edit after unchanged read" || order == "manual edit during another update" {
				wantTitle = "Y"
			}
			switch order {
			case "affirm with manual copies":
			case "correct predecessor":
				y.Title, y.ReleaseDate = "訂正されたY", "2026-12-22"
				wantTitle = y.Title
			case "move predecessor earlier":
				y.Title, y.ReleaseDate = "訂正されたY", "2026-12-17"
				wantTitle = y.Title
			case "reaffirm successor", "reaffirm successor with manual copies":
				x.Title, x.ReleaseDate, x.Authors = "訂正されたX", "2026-12-23", y.Authors
				wantTitle = x.Title
			default:
				y.Authors = x.Authors
			}
			denial = confirmedHitCatalog(x)
			denial.products[y.ASIN] = confirmedHitCatalog(y).products[y.ASIN]
			wantNotices := 2
			if order == "successor response lost" || order == "older candidate between denials" {
				denial.products[z.ASIN] = confirmedHitCatalog(z).products[z.ASIN]
				wantNotices++
			}
			var target storage.ObjectStore = store
			if strings.HasSuffix(order, "during another update") {
				target = &storeBeforePut{ObjectStore: store, key: keys.Authors, run: func() {
					if order == "manual edit during another update" {
						store.Seed(keys.Authors, string(delayed.body))
					} else if err := store.Put(t.Context(), keys.Authors, delayed.body, delayed.options); err != nil {
						t.Fatal(err)
					}
				}}
			}
			restarted, out := testRunner(target, keys, denial)
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != wantNotices {
				t.Fatalf("restart error=%v notifications=%v", err, out.messages)
			}
			rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if order == "affirm with manual copies" {
				var ownedRowCopies, manualRows int
				for _, row := range rows {
					if row.Author.Name != "作者A" || row.Author.LatestReleaseTitle != y.Title ||
						row.Author.LatestReleaseDate.Format(time.DateOnly) != y.ReleaseDate {
						continue
					}
					if string(row.Extra["OwnedMemo"]) == `"keep"` && row.Extra["ManualMemo"] == nil {
						ownedRowCopies++
					}
					if string(row.Extra["ManualMemo"]) == `"keep"` && row.Extra["OwnedMemo"] == nil {
						manualRows++
					}
				}
				if err != nil || len(rows) != 5 || ownedRowCopies != 3 || manualRows != 1 {
					t.Fatalf("reaffirmation changed manual copies: %+v error=%v", rows, err)
				}
				return
			}
			wantRows := 3
			if copyAfterRestore {
				wantRows = 4
				if !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
					return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == y.Title && row.Extra["OwnedMemo"] != nil
				}) {
					t.Fatalf("manual copy was overwritten: %+v", rows)
				}
			}
			if multipleOrigins {
				wantRows = 5
				if order == "deny after correcting copied rows" || order == "deny after second correction with copy" {
					wantRows = 6
					manualTitle := y.Title
					if order == "deny after second correction with copy" {
						manualTitle = "訂正されたY"
					}
					if !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
						return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == manualTitle && string(row.Extra["OtherMemo"]) == `"same"`
					}) {
						t.Fatalf("denial overwrote the old manual copy: %+v", rows)
					}
				}
				var originals []string
				for _, row := range rows {
					if row.Author.Name == "作者A" && strings.HasPrefix(row.Author.LatestReleaseTitle, "旧作") && string(row.Extra["OtherMemo"]) == `"same"` {
						originals = append(originals, row.Author.LatestReleaseTitle)
					}
				}
				slices.Sort(originals)
				wantOriginals := []string{"旧作一", "旧作二"}
				if equalOrigins {
					wantOriginals[1] = wantOriginals[0]
				}
				if !slices.Equal(originals, wantOriginals) {
					t.Fatalf("original rows were not restored: %+v", rows)
				}
			}
			if order == "reaffirm successor with manual copies" {
				wantRows = 5
			}
			if err != nil || len(rows) != wantRows || !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
				return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == wantTitle && row.Extra["OwnedMemo"] != nil && row.Extra["ManualMemo"] == nil
			}) || !slices.ContainsFunc(rows, func(row storage.AuthorRecord) bool {
				return row.Author.Name == "作者A" && row.Author.LatestReleaseTitle == "Y" && row.Extra["ManualMemo"] != nil && row.Extra["OwnedMemo"] == nil
			}) {
				t.Fatalf("denying both candidates did not restore the original and retain manual Y: %+v error=%v", rows, err)
			}
		})
	}
}

func TestAuthorRetryMergesUnchangedRowsAfterAnUnrelatedEdit(t *testing.T) {
	store, keys := checkFixtures()
	const first = `[{"Name":"A","LatestReleaseTitle":"旧作","LatestReleaseDate":"2026-12-01","Custom":"owned"},
		{"Name":"A","LatestReleaseTitle":"作品X","LatestReleaseDate":"2026-12-18","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5","Memo":"manual"},`
	store.Seed(keys.Authors, first+`{"Name":"B"}]`)
	conflict := &storeBeforePut{ObjectStore: store, key: keys.Authors, run: func() {
		store.Seed(keys.Authors, first+`{"Name":"B","Memo":"edited"}]`)
	}}
	authors := storage.NewAuthorFileStore(conflict, keys.Authors)
	var history []storage.AuthorReleaseWrite
	release := storage.AuthorRelease{Title: "作品X", Date: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), URL: "https://www.amazon.co.jp/dp/B0HN1P7RV5"}
	if _, _, err := authors.ApplyAuthorRelease(t.Context(), "A", release, storage.AuthorReleaseUpdate{
		RecordWrites: func(writes []storage.AuthorReleaseWrite) (func(error) error, error) {
			return func(err error) error {
				if err == nil {
					history = writes
				}
				return nil
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	body := mustObject(t, store, keys.Authors)
	rows, err := storage.DecodeAuthors([]byte(body))
	if err != nil || len(rows) != 2 || len(history) != 1 || len(history[0].OriginalRows) != 2 ||
		!strings.Contains(body, `"owned"`) || !strings.Contains(body, `"manual"`) || !strings.Contains(body, `"edited"`) {
		t.Fatalf("rows=%s history=%+v error=%v", body, history, err)
	}
}

func TestRejectingTwoCandidatesDoesNotRestoreTheEarlierRejectedRelease(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[
		{"Name":"作者A","LatestReleaseDate":"2026-12-01","LatestReleaseTitle":"元の最新作"},
		{"Name":"作者B"}
	]`)
	earlier, later := sampleKindleHit(), sampleKindleHit()
	earlier.Authors = []string{"作者A"}
	later.Authors = earlier.Authors
	later.ASIN, later.ReleaseDate = "B0JN1P7RV5", "2026-12-25"
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys,
		testCatalog{authorHits: map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {earlier, later}}}})
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) ||
		len(first.journal.state.Pending) != 2 || !strings.Contains(mustObject(t, store, keys.Authors), later.ASIN) {
		t.Fatalf("first error=%v pending=%d authors=%s", err, len(first.journal.state.Pending), mustObject(t, store, keys.Authors))
	}
	earlier.Authors, later.Authors = []string{"作者B"}, []string{"作者B"}
	catalog := confirmedHitCatalog(earlier)
	catalog.products[later.ASIN] = confirmedHitCatalog(later).products[later.ASIN]
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 2 {
		t.Fatalf("retry error=%v notifications=%v", err, out.messages)
	}
	authors, err := restarted.authors.Authors(t.Context())
	if err != nil || !slices.ContainsFunc(authors, func(author book.Author) bool {
		return author.Name == "作者A" && author.LatestReleaseTitle == "元の最新作"
	}) {
		t.Fatalf("rejected release restored: %+v error=%v", authors, err)
	}
}

func TestTransientResumeLookupFailureStillAllowsSearchToVerifyNewRelease(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	catalog := testCatalog{
		hits: map[string][]amazon.SearchHit{
			"kindle": {hit}, "books": {{Edition: hit.Edition, LinkedEdition: true}},
		},
		products: make(map[string]amazon.Product),
	}
	runner, out := testRunner(store, keys, catalog)
	product := amazon.Product{
		Edition: hit.Edition, Title: "確認後の作品", Authors: hit.Authors, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen,
	}
	attempts := 0
	runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) {
		attempts++
		if attempts == 2 {
			catalog.products[asin] = product
		}
	}}
	date, err := time.Parse(time.DateOnly, hit.ReleaseDate)
	if err != nil {
		t.Fatal(err)
	}
	record := runner.bookRecord(product, date, book.NewPrice(773), runner.now())
	if err := runner.savePending(candidateWork{
		Kind: NewRelease, Kindle: storage.BookRecord{Book: record}, Author: hit.Authors[0], Notify: true,
		AuthorRelease: productAuthorRelease(record, hit.Authors, hit.PriceYen),
	}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(t.Context(), NewRelease); err == nil || attempts != 2 || len(out.messages) != 1 {
		t.Fatalf("first run error=%v attempts=%d notifications=%v", err, attempts, out.messages)
	}
	if err := runner.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
		t.Fatalf("retry error=%v notifications=%v", err, out.messages)
	}
}

func TestLowPriceFromLinkedEditionOverridesStaleCardsForPendingRelease(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	price := 100
	product := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, Authors: hit.Authors, PriceYen: &price}
	linked := amazon.SearchHit{Edition: hit.Edition, LinkedEdition: true}
	path := filepath.Join(t.TempDir(), "candidates.json")
	catalog := testCatalog{
		hits:     map[string][]amazon.SearchHit{"books": {linked}},
		products: map[string]amazon.Product{hit.ASIN: product},
	}
	first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	date, err := time.Parse(time.DateOnly, hit.ReleaseDate)
	if err != nil {
		t.Fatal(err)
	}
	pending := candidateWork{
		Kind: NewRelease, Kindle: storage.BookRecord{Book: first.bookRecord(product, date, book.NewPrice(773), first.now())},
		Author: hit.Authors[0], Notify: true,
	}
	oldPrice := 773
	pending.AuthorRelease = productAuthorRelease(pending.Kindle.Book, hit.Authors, &oldPrice)
	firstLookups := 0
	first.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) {
		firstLookups++
		priced := product
		if firstLookups == 1 {
			priced.PriceYen = &oldPrice
		}
		catalog.products[asin] = priced
	}}
	if err := first.savePending(pending); err != nil {
		t.Fatal(err)
	}
	if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatalf("first error=%v", err)
	}
	restarted, out := testRunner(store, keys, testCatalog{
		hits: map[string][]amazon.SearchHit{"kindle": {hit}}, products: catalog.products,
	})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 ||
		mustObject(t, store, keys.Upcoming) != "[]" || mustObject(t, store, keys.Notified) != "[]" {
		t.Fatalf("restart error=%v notifications=%v upcoming=%s", err, out.messages, mustObject(t, store, keys.Upcoming))
	}
	catalog.hits["kindle"] = []amazon.SearchHit{hit}
	lookups := 0
	restarted.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) {
		lookups++
		if lookups == 2 {
			qualified := 925
			product.PriceYen = &qualified
			catalog.products[asin] = product
		}
	}}
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 || lookups != 2 {
		t.Fatalf("same run reassessment error=%v lookups=%d notifications=%v", err, lookups, out.messages)
	}
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 ||
		!strings.Contains(mustObject(t, store, keys.Upcoming), `"CurrentPrice": 925`) {
		t.Fatalf("qualified run error=%v notifications=%v", err, out.messages)
	}
}

func TestRefreshedPendingNewReleaseSavesLatestProductDetailsAfterRestart(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	product := amazon.Product{Edition: hit.Edition, Title: "訂正後の題名", ReleaseDate: "2026-12-22", Authors: hit.Authors, PriceYen: hit.PriceYen}
	catalog := testCatalog{
		hits:     map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}},
		products: map[string]amazon.Product{hit.ASIN: product},
	}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	oldBook := first.bookRecord(amazon.Product{Edition: hit.Edition, Title: hit.Title},
		time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), book.NewPrice(773), first.now())
	if err := first.savePending(candidateWork{
		Kind: NewRelease, Kindle: storage.BookRecord{Book: oldBook}, Author: hit.Authors[0], Notify: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.checkAuthor(t.Context(), hit.Authors[0], hit.Authors, newReleaseChecks()); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatalf("first error=%v", err)
	}
	if got := first.journal.state.Pending[hit.ASIN].Kindle.Book; got.Title != product.Title ||
		got.ReleaseDate.Format(time.DateOnly) != product.ReleaseDate {
		t.Fatalf("pending book=%+v", got)
	}
	restarted, out := testRunner(store, keys, testCatalog{products: catalog.products})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{keys.Upcoming, keys.Notified} {
		if got := mustObject(t, store, key); !strings.Contains(got, product.Title) || !strings.Contains(got, product.ReleaseDate) {
			t.Fatalf("%s=%s", key, got)
		}
	}
	if len(out.messages) != 1 || !strings.Contains(out.messages[0], product.Title) ||
		!strings.Contains(out.messages[0], product.ReleaseDate) {
		t.Fatalf("notifications=%v", out.messages)
	}
}

func TestLinkedEditionDiscardsUnwrittenNewReleaseWithExcludedTitle(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	product := amazon.Product{Edition: hit.Edition, Title: "除外対象", ReleaseDate: hit.ReleaseDate, Authors: hit.Authors, PriceYen: hit.PriceYen}
	catalog := testCatalog{
		hits:     map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}},
		products: map[string]amazon.Product{hit.ASIN: product},
	}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(store, keys, catalog)
	first.journal = NewCandidateJournal(path)
	record := first.bookRecord(amazon.Product{Edition: hit.Edition, Title: hit.Title}, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		book.NewPrice(773), first.now())
	if err := first.savePending(candidateWork{
		Kind: NewRelease, Kindle: storage.BookRecord{Book: record}, Author: hit.Authors[0], Notify: true,
	}); err != nil {
		t.Fatal(err)
	}
	releaseRun := newReleaseChecks()
	const coauthor = "共著者"
	hit.Authors = append(hit.Authors, coauthor)
	if err := first.checkAuthor(t.Context(), hit.Authors[0], hit.Authors, releaseRun); err != nil {
		t.Fatal(err)
	}
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
	first.catalog = catalog
	if err := first.checkAuthor(t.Context(), coauthor, hit.Authors, releaseRun); err != nil {
		t.Fatal(err)
	}
	restarted, out := testRunner(store, keys, testCatalog{})
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if _, exists := restarted.journal.state.Pending[hit.ASIN]; exists || mustObject(t, store, keys.Upcoming) != "[]" ||
		mustObject(t, store, keys.Notified) != "[]" || len(out.messages) != 0 {
		t.Fatalf("state=%+v notifications=%v", restarted.journal.state, out.messages)
	}
}

func TestReadyNewReleaseUsesManuallyCorrectedUpcomingTitleAndDate(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	original := amazon.Product{Edition: hit.Edition, Title: "除外対象", Authors: hit.Authors}
	runner, out := testRunner(store, keys, testCatalog{})
	oldBook := runner.bookRecord(original, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), book.NewPrice(773), runner.now())
	corrected := oldBook
	corrected.Title = "手動修正した題名"
	corrected.ReleaseDate = time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	if _, err := runner.upcoming.InsertIfMissing(t.Context(), corrected); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.notified.InsertIfMissing(t.Context(), oldBook); err != nil {
		t.Fatal(err)
	}
	if err := runner.savePending(candidateWork{
		Kind: NewRelease, Kindle: storage.BookRecord{Book: oldBook}, Author: hit.Authors[0],
		AuthorRelease: productAuthorRelease(oldBook, hit.Authors, nil), UpcomingSaved: true, NotificationReady: true, Notify: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if len(out.messages) != 1 || !strings.Contains(out.messages[0], corrected.Title) ||
		!strings.Contains(out.messages[0], "2026-12-22") || strings.Contains(mustObject(t, store, keys.Authors), oldBook.Title) {
		t.Fatalf("notifications=%v authors=%s", out.messages, mustObject(t, store, keys.Authors))
	}
}

func testPendingPaperAuthorUpdate(t *testing.T, newDate string, started bool) {
	t.Helper()
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen, Authors: hit.Authors}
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
	if !dateChanged && !started {
		staleHit.ReleaseDate, staleHit.Title = "2026-12-25", "古い題名"
		staleHit.Authors = []string{"別の作者"}
		newCatalog.hits["kindle"] = []amazon.SearchHit{staleHit}
	}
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
	if authors := mustObject(t, store, keys.Authors); !strings.Contains(authors, hit.ASIN) ||
		!strings.Contains(authors, newDate) || !strings.Contains(authors, hit.Title) {
		t.Fatalf("authors before paper resumes=%s", authors)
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
		{"", "発売未定", false},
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

type delayedAuthorRestore struct {
	storage.ObjectStore
	body    []byte
	options storage.PutOptions
}

func (s *delayedAuthorRestore) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if opts.RestoreID == "" {
		return s.ObjectStore.Put(ctx, key, data, opts)
	}
	s.body, s.options = slices.Clone(data), opts
	return context.DeadlineExceeded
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
	key  string
	run  func()
	when func([]byte) bool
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
	restarted, out := testRunner(failing, keys, confirmedHitCatalog(hit))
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
	restarted, out := testRunner(store, keys, confirmedHitCatalog(first))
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
	if s.key == key && s.run != nil && (s.when == nil || s.when(data)) {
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

func TestPaperNotificationReadsPaperAfterNotifiedWrite(t *testing.T) {
	for _, name := range []string{"release changed", "price changed"} {
		t.Run(name, func(t *testing.T) {
			store, keys := checkFixtures()
			const asin = "B0GT2KKGD7"
			const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
			store.Seed(keys.Paper, original)
			hit := sampleKindleHit()
			kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
			paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
			edited := strings.Replace(original, "814", "880", 1)
			wantNotice := name == "price changed"
			if !wantNotice {
				edited = strings.Replace(edited, "2026-12-18", "2026-12-21", 1)
			}
			change := &storeBeforePut{ObjectStore: store, key: keys.Notified, run: func() { store.Seed(keys.Paper, edited) }}
			runner, out := testRunner(change, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
			if err := runner.Run(t.Context(), PaperToKindle); err != nil {
				t.Fatal(err)
			}
			if got := mustObject(t, store, keys.Paper); got != edited ||
				wantNotice && (len(out.messages) != 1 || !strings.Contains(out.messages[0], "880円")) ||
				!wantNotice && len(out.messages) != 0 {
				t.Fatalf("paper=%s notifications=%v", got, out.messages)
			}
		})
	}
}

func TestProcessedPaperIsHiddenAndRecheckedWhenItsMatchChanges(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","Title":"紙の本","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(store, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	resumed, out := testRunner(store, keys, catalog)
	resumed.journal = NewCandidateJournal(path)
	var requests []string
	resumed.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) { requests = append(requests, asin) }}
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil || len(requests) != 0 || !strings.Contains(out.published["paper"], "合計 0冊") || mustObject(t, store, keys.Paper) != original {
		t.Fatalf("run error=%v Amazon=%v paper=%s", err, requests, mustObject(t, store, keys.Paper))
	}
	edited := strings.Replace(original, `"CurrentPrice":814`, `"CurrentPrice":814,"Memo":"manual"`, 1)
	store.Seed(keys.Paper, edited)
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil || !slices.Equal(requests, []string{asin, kindle.ASIN}) ||
		mustObject(t, store, keys.Paper) != edited {
		t.Fatalf("edited run error=%v Amazon=%v paper=%s", err, requests, mustObject(t, store, keys.Paper))
	}
	requests = nil
	savedKindle := mustObject(t, store, keys.Upcoming)
	store.Seed(keys.Upcoming, "[]")
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil || !slices.Equal(requests, []string{asin, kindle.ASIN}) ||
		!strings.Contains(out.published["paper"], "合計 1冊") || len(out.messages) != 0 {
		t.Fatalf("removed run error=%v Amazon=%v Gist=%q notifications=%v", err, requests, out.published["paper"], out.messages)
	}
	requests = nil
	paper.Editions = nil
	catalog.products[asin] = paper
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil || !slices.Equal(requests, []string{asin}) {
		t.Fatalf("removed edition error=%v Amazon=%v", err, requests)
	}
	requests = nil
	store.Seed(keys.Upcoming, savedKindle)
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil || !slices.Equal(requests, []string{asin}) ||
		!strings.Contains(out.published["paper"], "合計 1冊") {
		t.Fatalf("readded Kindle error=%v Amazon=%v Gist=%q", err, requests, out.published["paper"])
	}
}

func TestRefutedPaperMatchStaysInvalidWhenAnotherEditionFails(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: "2026-12-21"}
	other := amazon.Edition{ASIN: "B0HH8R286V", Format: "kindle"}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition, other}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	runner, out := testRunner(store, keys, catalog)
	source, exists, err := runner.paper.Record(t.Context(), asin)
	if err != nil || !exists {
		t.Fatalf("paper exists=%v error=%v", exists, err)
	}
	matched := book.KindleBook{ASIN: kindle.ASIN, ReleaseDate: source.Book.ReleaseDate}
	if err := runner.rememberPaperMatch(source, nil, matched); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(t.Context(), PaperToKindle); err == nil {
		t.Fatal("missing edition error was not reported")
	}
	if _, exists := runner.journal.state.PaperMatches[asin]; exists {
		t.Fatal("refuted edition match survived")
	}
	if _, err := runner.upcoming.InsertIfMissing(t.Context(), matched); err != nil {
		t.Fatal(err)
	}
	if err := runner.refreshGist(t.Context(), PaperToKindle); err != nil || !strings.Contains(out.published["paper"], "合計 1冊") {
		t.Fatalf("refresh error=%v Gist=%q", err, out.published["paper"])
	}
}

func TestOnlyConfirmedNonKindleFormatInvalidatesPaperMatch(t *testing.T) {
	for _, scenario := range []struct {
		format       string
		unclassified bool
	}{
		{"paper", false}, {"other", false}, {"unknown", false}, {"fetch error", false},
		{"paper", true}, {"other", true}, {"unknown", true}, {"fetch error", true},
	} {
		format := scenario.format
		name := format
		if scenario.unclassified {
			name += " with unclassified link"
		}
		t.Run(name, func(t *testing.T) {
			store, keys := checkFixtures()
			const asin = "B0GT2KKGD7"
			paperJSON := `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
			if scenario.unclassified {
				paperJSON = `[{"ASIN":"B0GT2KKGD7","CurrentPrice":814}]`
			}
			store.Seed(keys.Paper, paperJSON)
			hit := sampleKindleHit()
			paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{hit.Edition}}
			alternative := amazon.Edition{ASIN: "B0HH8R286V", Format: "kindle"}
			if scenario.unclassified {
				paper.Editions = []amazon.Edition{alternative}
				paper.UnclassifiedEditions = []string{hit.ASIN}
			}
			catalog := testCatalog{products: map[string]amazon.Product{asin: paper}}
			if scenario.unclassified {
				catalog.products[alternative.ASIN] = amazon.Product{
					Edition: alternative, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen,
				}
			}
			if format != "fetch error" {
				catalog.products[hit.ASIN] = amazon.Product{Edition: amazon.Edition{ASIN: hit.ASIN, Format: format}}
			}
			runner, out := testRunner(store, keys, catalog)
			var lookups []string
			runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) { lookups = append(lookups, id) }}
			source, exists, err := runner.paper.Record(t.Context(), asin)
			if err != nil || !exists {
				t.Fatalf("paper exists=%v error=%v", exists, err)
			}
			date, err := time.Parse(time.DateOnly, hit.ReleaseDate)
			if err != nil {
				t.Fatal(err)
			}
			matched := book.KindleBook{ASIN: hit.ASIN, ReleaseDate: date}
			if err := runner.rememberPaperMatch(source, nil, matched); err != nil {
				t.Fatal(err)
			}
			if err := runner.Run(t.Context(), PaperToKindle); err == nil {
				t.Fatal("missing Kindle edition was not reported")
			}
			wantLookups := []string{asin, hit.ASIN}
			if scenario.unclassified {
				wantLookups = []string{asin, alternative.ASIN, hit.ASIN}
			}
			if !slices.Equal(lookups, wantLookups) {
				t.Fatalf("edition was not checked: %v", lookups)
			}
			invalid := format == "paper" || format == "other"
			if _, found := runner.journal.state.PaperMatches[asin]; found == invalid {
				t.Fatalf("paper match exists=%v, format=%s", found, format)
			}
			if _, err := runner.upcoming.InsertIfMissing(t.Context(), matched); err != nil {
				t.Fatal(err)
			}
			want := "合計 0冊"
			if invalid {
				want = "合計 1冊"
			}
			if err := runner.refreshGist(t.Context(), PaperToKindle); err != nil || !strings.Contains(out.published["paper"], want) {
				t.Fatalf("refresh error=%v Gist=%q", err, out.published["paper"])
			}
		})
	}
}

func TestMatchingAlternativeKeepsExistingPaperMatchWithoutProofAgainstIt(t *testing.T) {
	for _, mode := range []string{"unclassified", "reclassified old", "unknown product", "fetch failure"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
			prior := sampleKindleHit()
			alt := amazon.Edition{ASIN: "B0HH8R286V", Format: "kindle"}
			paper := amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{alt}}
			if mode == "unclassified" || mode == "reclassified old" {
				paper.UnclassifiedEditions = []string{prior.ASIN}
			} else {
				paper.Editions = append([]amazon.Edition{prior.Edition}, paper.Editions...)
			}
			catalog := testCatalog{products: map[string]amazon.Product{
				paperASIN: paper, alt.ASIN: {Edition: alt, Title: "別の電子版", ReleaseDate: prior.ReleaseDate, PriceYen: prior.PriceYen},
			}}
			if mode == "unknown product" {
				catalog.products[prior.ASIN] = amazon.Product{Edition: amazon.Edition{ASIN: prior.ASIN, Format: "unknown"}}
			}
			if mode == "reclassified old" {
				catalog.products[prior.ASIN] = amazon.Product{Edition: amazon.Edition{ASIN: prior.ASIN, Format: "paper"}}
			}
			runner, out := testRunner(store, keys, catalog)
			path := filepath.Join(t.TempDir(), "candidates.json")
			runner.journal = NewCandidateJournal(path)
			var lookups []string
			runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) { lookups = append(lookups, id) }}
			source, exists, err := runner.paper.Record(t.Context(), paperASIN)
			if err != nil || !exists {
				t.Fatalf("paper exists=%v error=%v", exists, err)
			}
			if err := runner.rememberPaperMatch(source, nil, book.KindleBook{ASIN: prior.ASIN, ReleaseDate: source.Book.ReleaseDate}); err != nil {
				t.Fatal(err)
			}
			if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 1 ||
				!strings.Contains(mustObject(t, store, keys.Upcoming), alt.ASIN) {
				t.Fatalf("run error=%v notifications=%v", err, out.messages)
			}
			want := []string{paperASIN, prior.ASIN, alt.ASIN}
			if mode == "unclassified" || mode == "reclassified old" {
				want = []string{paperASIN, alt.ASIN, prior.ASIN}
			}
			got := runner.journal.state.PaperMatches[paperASIN]
			var wantMatches []string
			if mode == "reclassified old" {
				wantMatches = []string{alt.ASIN}
			} else {
				wantMatches = []string{prior.ASIN, alt.ASIN}
			}
			var actualMatches []string
			for _, edition := range got.editions() {
				actualMatches = append(actualMatches, edition.KindleASIN)
			}
			if !slices.Equal(actualMatches, wantMatches) || !slices.Equal(lookups, want) {
				t.Fatalf("retained match=%+v lookups=%v", got, lookups)
			}
			restarted, out := testRunner(store, keys, catalog)
			restarted.journal = NewCandidateJournal(path)
			lookups = nil
			restarted.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) { lookups = append(lookups, id) }}
			if err := restarted.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 || len(lookups) != 0 ||
				!strings.Contains(out.published["paper"], "合計 0冊") {
				t.Fatalf("repeat error=%v lookups=%v notifications=%v Gist=%q", err, lookups, out.messages, out.published["paper"])
			}
			if mode == "reclassified old" {
				store.Seed(keys.Upcoming, "[{\"ASIN\":\""+prior.ASIN+"\",\"ReleaseDate\":\"2026-12-18\"}]")
				if err := restarted.refreshGist(t.Context(), PaperToKindle); err != nil ||
					!strings.Contains(out.published["paper"], "合計 1冊") {
					t.Fatalf("stale old edition hid paper: error=%v Gist=%q", err, out.published["paper"])
				}
			}
		})
	}
}

func TestEditedPaperUsesSavedAlternativeWhenPrimaryWasRemoved(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`
	store.Seed(keys.Paper, original)
	primary, alternative := sampleKindleHit(), sampleKindleHit()
	alternative.ASIN = "B0HH8R286V"
	catalog := confirmedHitCatalog(primary)
	catalog.products[alternative.ASIN] = confirmedHitCatalog(alternative).products[alternative.ASIN]
	catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
		Editions: []amazon.Edition{primary.Edition, alternative.Edition}}
	runner, out := testRunner(store, keys, catalog)
	source, exists, err := runner.paper.Record(t.Context(), paperASIN)
	if err != nil || !exists {
		t.Fatalf("paper exists=%v error=%v", exists, err)
	}
	for _, hit := range []amazon.SearchHit{primary, alternative} {
		if err := runner.rememberPaperMatch(source, nil, book.KindleBook{ASIN: hit.ASIN, ReleaseDate: source.Book.ReleaseDate}); err != nil {
			t.Fatal(err)
		}
	}
	store.Seed(keys.Notified, "[{\"ASIN\":\""+primary.ASIN+"\",\"ReleaseDate\":\"2026-12-18\"}]")
	store.Seed(keys.Upcoming, "[{\"ASIN\":\""+alternative.ASIN+"\",\"ReleaseDate\":\"2026-12-18\"}]")
	store.Seed(keys.Paper, strings.Replace(original, "814", `814,"Memo":"edited"`, 1))
	var lookups []string
	runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) { lookups = append(lookups, id) }}
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
		!slices.Equal(lookups, []string{paperASIN, primary.ASIN, alternative.ASIN}) ||
		!strings.Contains(out.published["paper"], "合計 0冊") {
		t.Fatalf("run error=%v lookups=%v notifications=%v Gist=%q", err, lookups, out.messages, out.published["paper"])
	}
	lookups = nil
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 || len(lookups) != 0 {
		t.Fatalf("repeat error=%v lookups=%v notifications=%v", err, lookups, out.messages)
	}
}

func TestPaperUsesSavedAlternativeWhilePrimaryIsPending(t *testing.T) {
	yen := 773
	for name, price := range map[string]*int{"missing price": nil, "priced": &yen} {
		t.Run(name, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			primary, alternative := sampleKindleHit(), sampleKindleHit()
			alternative.ASIN, alternative.PriceYen = "B0HH8R286V", price
			store.Seed(keys.Upcoming, `[{"ASIN":"B0HH8R286V","Title":"保存済み","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
			catalog := confirmedHitCatalog(primary)
			catalog.products[alternative.ASIN] = confirmedHitCatalog(alternative).products[alternative.ASIN]
			catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
				Editions: []amazon.Edition{primary.Edition, alternative.Edition}}
			runner, out := testRunner(store, keys, catalog)
			if err := runner.savePending(candidateWork{
				Kind: NewRelease, Kindle: storage.BookRecord{Book: book.KindleBook{ASIN: primary.ASIN}},
			}); err != nil {
				t.Fatal(err)
			}
			if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
				!strings.Contains(out.published["paper"], "合計 0冊") {
				t.Fatalf("run error=%v notifications=%v Gist=%q", err, out.messages, out.published["paper"])
			}
			if match := runner.journal.state.PaperMatches[paperASIN]; match.KindleASIN != alternative.ASIN {
				t.Fatalf("matching saved alternative was skipped: %+v", match)
			}
			if got := mustObject(t, store, keys.Notified); !strings.Contains(got, `"CurrentPrice": 600`) ||
				!strings.Contains(got, alternative.ASIN) {
				t.Fatalf("notified record should use existing Upcoming data: %s", got)
			}
		})
	}
}

func TestPaperPrefersSavedAlternativeToNewPrimary(t *testing.T) {
	for _, mode := range []string{"already notified", "new release notification pending"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			primary, alternative := sampleKindleHit(), sampleKindleHit()
			alternative.ASIN = "B0HH8R286V"
			const saved = `[{"ASIN":"B0HH8R286V","Title":"保存済み","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
			store.Seed(keys.Upcoming, saved)
			catalog := confirmedHitCatalog(primary)
			catalog.products[alternative.ASIN] = confirmedHitCatalog(alternative).products[alternative.ASIN]
			catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
				Editions: []amazon.Edition{primary.Edition, alternative.Edition}}
			runner, out := testRunner(store, keys, catalog)
			wantNotified := saved
			wantPending := mode == "new release notification pending"
			if wantPending {
				wantNotified = "[]"
				if err := runner.savePending(candidateWork{Kind: NewRelease, UpcomingSaved: true, Notify: true,
					Kindle: storage.BookRecord{Book: book.KindleBook{ASIN: alternative.ASIN}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			store.Seed(keys.Notified, wantNotified)
			if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
				mustObject(t, store, keys.Upcoming) != saved || mustObject(t, store, keys.Notified) != wantNotified ||
				runner.journal.state.PaperMatches[paperASIN].KindleASIN != alternative.ASIN {
				t.Fatalf("run error=%v notifications=%v match=%+v", err, out.messages, runner.journal.state.PaperMatches[paperASIN])
			}
			if pending, exists := runner.journal.state.Pending[alternative.ASIN]; exists != wantPending || exists && !pending.Notify {
				t.Fatalf("paper check disturbed the existing notification: %+v", pending)
			}
		})
	}
}

func TestPaperContinuesPastUnsavedPendingEdition(t *testing.T) {
	yen := 100
	for name, price := range map[string]*int{"missing price": nil, "priced": &yen} {
		t.Run(name, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			primary, alternative := sampleKindleHit(), sampleKindleHit()
			primary.PriceYen, alternative.ASIN = price, "B0HH8R286V"
			catalog := confirmedHitCatalog(primary)
			catalog.products[alternative.ASIN] = confirmedHitCatalog(alternative).products[alternative.ASIN]
			catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
				Editions: []amazon.Edition{primary.Edition, alternative.Edition}}
			runner, out := testRunner(store, keys, catalog)
			if err := runner.savePending(candidateWork{
				Kind: NewRelease, Kindle: storage.BookRecord{Book: book.KindleBook{ASIN: primary.ASIN}},
			}); err != nil {
				t.Fatal(err)
			}
			if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 1 ||
				!strings.Contains(mustObject(t, store, keys.Upcoming), alternative.ASIN) ||
				runner.journal.state.PaperMatches[paperASIN].KindleASIN != alternative.ASIN {
				t.Fatalf("run error=%v notifications=%v match=%+v", err, out.messages, runner.journal.state.PaperMatches[paperASIN])
			}
		})
	}
}

func TestPaperKeepsPurchasablePrimaryOverLaterUnsavedPendingEdition(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	primary, alternative := sampleKindleHit(), sampleKindleHit()
	price := 100
	alternative.ASIN, alternative.PriceYen = "B0HH8R286V", &price
	catalog := confirmedHitCatalog(primary)
	catalog.products[alternative.ASIN] = confirmedHitCatalog(alternative).products[alternative.ASIN]
	catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
		Editions: []amazon.Edition{primary.Edition, alternative.Edition}}
	runner, out := testRunner(store, keys, catalog)
	if err := runner.savePending(candidateWork{Kind: NewRelease,
		Kindle: storage.BookRecord{Book: book.KindleBook{ASIN: alternative.ASIN}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 1 ||
		runner.journal.state.PaperMatches[paperASIN].KindleASIN != primary.ASIN {
		t.Fatalf("run error=%v notifications=%v match=%+v", err, out.messages, runner.journal.state.PaperMatches[paperASIN])
	}
}

func TestPaperMatchRecordsExistingUpcomingWithoutClaimingNotification(t *testing.T) {
	for _, phase := range []string{"before release", "after release"} {
		t.Run(phase, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			hit := sampleKindleHit()
			catalog := confirmedHitCatalog(hit)
			catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
			catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{hit.Edition}}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, catalog)
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatalf("first run did not leave a rejected Upcoming write: %v", err)
			}
			store.Seed(keys.Upcoming, `[{"ASIN":"`+hit.ASIN+`","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
			matcher, out := testRunner(store, keys, catalog)
			matcher.journal = NewCandidateJournal(path)
			if err := matcher.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
				!matcher.journal.state.Seen[hit.ASIN] || mustObject(t, store, keys.Notified) != "[]" ||
				!strings.Contains(out.published["paper"], "合計 0冊") {
				t.Fatalf("observed edition was not recorded without notifying: %v, %v", err, out.messages)
			}
			store.Seed(keys.Upcoming, "[]")
			restarted, out := testRunner(store, keys, catalog)
			restarted.journal = NewCandidateJournal(path)
			if phase == "after release" {
				restarted.now = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
			}
			if err := restarted.Run(t.Context(), NewRelease); err != nil {
				t.Fatal(err)
			}
			if err := restarted.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
				mustObject(t, store, keys.Upcoming) != "[]" || mustObject(t, store, keys.Notified) != "[]" {
				t.Fatalf("manual deletion was undone after restart: %v, %v", err, out.messages)
			}
		})
	}
}

func TestPaperKeepsReconfirmedCachedEditionAfterSelectedEditionIsRemoved(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		store, keys := checkFixtures()
		const paperASIN = "B0GT2KKGD7"
		const source = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`
		store.Seed(keys.Paper, source)
		cached, selected := sampleKindleHit(), sampleKindleHit()
		selected.ASIN = "B0HH8R286V"
		catalog := confirmedHitCatalog(cached)
		catalog.products[selected.ASIN] = confirmedHitCatalog(selected).products[selected.ASIN]
		catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{cached.Edition}}
		const cachedRow = `{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":600}`
		store.Seed(keys.Unprocessed, "["+cachedRow+"]")
		path := filepath.Join(t.TempDir(), "candidates.json")
		first, _ := testRunner(store, keys, catalog)
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), PaperToKindle); err != nil || first.journal.state.PaperMatches[paperASIN].KindleASIN != cached.ASIN {
			t.Fatalf("initial match: %v, %+v", err, first.journal.state.PaperMatches[paperASIN])
		}
		store.Seed(keys.Unprocessed, "[]")
		store.Seed(keys.Upcoming, "["+cachedRow+`,{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
		store.Seed(keys.Paper, strings.Replace(source, "814", `814,"Memo":"edited"`, 1))
		paper := catalog.products[paperASIN]
		paper.Editions = []amazon.Edition{selected.Edition, cached.Edition}
		catalog.products[paperASIN] = paper
		var target storage.ObjectStore = store
		if interrupted {
			target = &failPutOnce{ObjectStore: store, key: keys.Notified, cause: storage.ErrWriteRejected}
		}
		recheck, out := testRunner(target, keys, catalog)
		recheck.journal = NewCandidateJournal(path)
		if err := recheck.Run(t.Context(), PaperToKindle); (err != nil) != interrupted || len(out.messages) != 0 {
			t.Fatalf("recheck: %v, %v", err, out.messages)
		}
		if matches := recheck.journal.state.PaperMatches[paperASIN].editions(); (!interrupted && len(matches) != 2) || !recheck.journal.state.ObservedUpcoming[cached.ASIN] {
			t.Fatalf("selected and cached editions must both be recorded: %+v", matches)
		}
		store.Seed(keys.Upcoming, "["+cachedRow+"]")
		restarted, out := testRunner(store, keys, testCatalog{})
		restarted.journal = NewCandidateJournal(path)
		if err := restarted.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 {
			t.Fatalf("unexpected recheck: %v, %v", err, out.messages)
		}
		if err := restarted.refreshGist(t.Context(), PaperToKindle); err != nil || !strings.Contains(out.published["paper"], "合計 0冊") {
			t.Fatalf("saved alternative lost after restart: %v, %q", err, out.published["paper"])
		}
	}
}

func TestPaperRecordsUpcomingRemovalForTrackedAndNotifiedEditions(t *testing.T) {
	for _, list := range []string{"tracked", "notified"} {
		t.Run(list, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			hit := sampleKindleHit()
			catalog := confirmedHitCatalog(hit)
			catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
			catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{hit.Edition}}
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, catalog)
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatalf("first run did not reject Upcoming: %v", err)
			}
			const saved = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
			store.Seed(keys.Upcoming, saved)
			key := keys.Unprocessed
			if list == "notified" {
				key = keys.Notified
			}
			store.Seed(key, saved)
			wrapped := &storeAfterGet{ObjectStore: store, key: keys.Upcoming}
			matcher, out := testRunner(wrapped, keys, catalog)
			matcher.journal = NewCandidateJournal(path)
			matcher.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) {
				if asin == hit.ASIN {
					wrapped.run = func() { store.Seed(keys.Upcoming, "[]") }
				}
			}}
			if err := matcher.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 || !matcher.journal.state.Seen[hit.ASIN] {
				t.Fatalf("manual deletion was not observed: %v, %v", err, out.messages)
			}
			restarted, out := testRunner(store, keys, catalog)
			restarted.journal = NewCandidateJournal(path)
			if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 || mustObject(t, store, keys.Upcoming) != "[]" {
				t.Fatalf("manual deletion was undone: %v, %v", err, out.messages)
			}
		})
	}
}

func TestUnwrittenPaperCandidateUsesSavedAlternativeOnRestart(t *testing.T) {
	for _, bothSaved := range []bool{false, true} {
		store, keys := checkFixtures()
		const paperASIN = "B0GT2KKGD7"
		store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
		primary, alternative := sampleKindleHit(), sampleKindleHit()
		alternative.ASIN = "B0HH8R286V"
		catalog := confirmedHitCatalog(primary)
		catalog.hits = map[string][]amazon.SearchHit{"kindle": {alternative}}
		catalog.products[alternative.ASIN] = confirmedHitCatalog(alternative).products[alternative.ASIN]
		catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
			Editions: []amazon.Edition{primary.Edition, alternative.Edition}}
		path := filepath.Join(t.TempDir(), "candidates.json")
		first, out := testRunner(rejectUpcomingStore{ObjectStore: store}, keys, catalog)
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), NewRelease); !errors.Is(err, storage.ErrWriteRejected) || len(first.journal.state.Pending) != 1 {
			t.Fatalf("alternative did not start as an unwritten new release: %v", err)
		}
		if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrWriteRejected) || len(out.messages) != 0 ||
			!slices.Equal(first.journal.state.Pending[primary.ASIN].PaperAlternatives, []string{alternative.ASIN}) {
			t.Fatalf("unwritten candidate did not retain its verified alternative: %v, %v", err, out.messages)
		}
		saved := `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
		if bothSaved {
			saved = saved[:len(saved)-1] + `,{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
		}
		store.Seed(keys.Upcoming, saved)
		restarted, out := testRunner(store, keys, testCatalog{})
		restarted.journal = NewCandidateJournal(path)
		if err := restarted.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
			restarted.journal.state.Seen[primary.ASIN] != bothSaved || len(restarted.journal.state.Pending) != 1 || !restarted.journal.state.Pending[alternative.ASIN].Notify ||
			mustObject(t, store, keys.Upcoming) != saved ||
			restarted.journal.state.PaperMatches[paperASIN].KindleASIN != alternative.ASIN {
			t.Fatalf("saved alternative was not used after restart: %v, %v", err, out.messages)
		}
		store.Seed(keys.Upcoming, "[]")
		if bothSaved {
			catalog.hits["kindle"] = append(catalog.hits["kindle"], primary)
		}
		releaseRestart, out := testRunner(store, keys, catalog)
		releaseRestart.journal = NewCandidateJournal(path)
		if err := releaseRestart.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 ||
			mustObject(t, store, keys.Upcoming) != "[]" || mustObject(t, store, keys.Notified) != "[]" {
			t.Fatalf("manual removal of the saved alternative was undone: %v, %v", err, out.messages)
		}
	}
}

func TestPaperRemembersUpcomingEvenWhenReleaseDayDiffers(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	hit := sampleKindleHit()
	store.Seed(keys.Upcoming, `[{"ASIN":"`+hit.ASIN+`","ReleaseDate":"2026-12-17"}]`)
	catalog := confirmedHitCatalog(hit)
	catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{hit.Edition}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	for range 2 {
		runner, out := testRunner(store, keys, catalog)
		runner.journal = NewCandidateJournal(path)
		if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 || !runner.journal.state.Seen[hit.ASIN] ||
			!strings.Contains(out.published["paper"], "合計 1冊") {
			t.Fatalf("unexpected match: %v, %v, %v", err, out.messages, out.published)
		}
		store.Seed(keys.Upcoming, "[]")
	}
}

type storeAfterGet struct {
	storage.ObjectStore
	key string
	run func()
}

func (s *storeAfterGet) Get(ctx context.Context, key string) (storage.Object, error) {
	obj, err := s.ObjectStore.Get(ctx, key)
	if err == nil && key == s.key && s.run != nil {
		run := s.run
		s.run = nil
		run()
	}
	return obj, err
}

func paperCatalogWithOptionalAlternative(withAlt bool) testCatalog {
	a, b := sampleKindleHit(), sampleKindleHit()
	b.ASIN = "B0HH8R286V"
	c := confirmedHitCatalog(a)
	p := amazon.Product{Edition: amazon.Edition{ASIN: "B0GT2KKGD7", Format: "paper"}, Editions: []amazon.Edition{a.Edition}}
	if withAlt {
		p.Editions = append(p.Editions, b.Edition)
		c.products[b.ASIN] = confirmedHitCatalog(b).products[b.ASIN]
	}
	c.products["B0GT2KKGD7"] = p
	return c
}

func TestPaperRecordsUpcomingBeforeCheckingCachedEdition(t *testing.T) {
	for _, change := range []string{"primary removed", "paper edited"} {
		t.Run(change, func(t *testing.T) {
			const paperASIN = "B0GT2KKGD7"
			const source = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`
			const primary = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":773}]`
			const alternative = `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
			s, k := checkFixtures()
			s.Seed(k.Paper, source)
			s.Seed(k.Unprocessed, alternative)
			s.Seed(k.Notified, alternative)
			path := filepath.Join(t.TempDir(), "journal.json")
			c := paperCatalogWithOptionalAlternative(true)
			p := c.products[paperASIN]
			p.Editions = p.Editions[1:]
			c.products[paperASIN] = p
			initial, _ := testRunner(s, k, c)
			initial.journal = NewCandidateJournal(path)
			if err := initial.Run(t.Context(), PaperToKindle); err != nil || initial.journal.state.PaperMatches[paperASIN].KindleASIN != "B0HH8R286V" {
				t.Fatalf("initial: %v", err)
			}
			s.Seed(k.Unprocessed, "[]")
			s.Seed(k.Paper, strings.Replace(source, "814", `814,"Memo":"edit"`, 1))
			s.Seed(k.Upcoming, primary)
			c = paperCatalogWithOptionalAlternative(true)
			p = c.products[paperASIN]
			p.Editions = p.Editions[:1]
			p.UnclassifiedEditions = []string{"B0HH8R286V"}
			c.products[paperASIN] = p
			f := &storeWithFailedUpcomingRead{ObjectStore: s, key: k.Upcoming, reads: 1}
			r, _ := testRunner(f, k, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); err == nil || !r.journal.state.Pending["B0HN1P7RV5"].UpcomingSaved {
				t.Fatalf("expected saved primary before read failure: %v", err)
			}
			if change == "paper edited" {
				s.Seed(k.Paper, strings.Replace(source, "814", `814,"Memo":"updated"`, 1))
				p.Editions = nil
				c.products[paperASIN] = p
			} else {
				s.Seed(k.Upcoming, "[]")
			}
			next, out := testRunner(s, k, c)
			next.journal = NewCandidateJournal(path)
			for range 2 {
				if err := next.Run(t.Context(), PaperToKindle); err != nil {
					t.Fatal(err)
				}
			}
			wantUpcoming := "[]"
			if change == "paper edited" {
				wantUpcoming = primary
				if !strings.Contains(out.published["paper"], "合計 1冊") {
					t.Fatalf("edited paper hidden by stale match: %s", out.published["paper"])
				}
			}
			if got := mustObject(t, s, k.Upcoming); got != wantUpcoming || len(out.messages) > 0 {
				t.Errorf("upcoming=%s sends=%d", got, len(out.messages))
			}
		})
	}
}

func TestPaperRecordsAnObservedEditionOnlyAfterSelection(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	const second = `{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}`
	store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"},`+second+"]")
	path := filepath.Join(t.TempDir(), "candidates.json")
	c := paperCatalogWithOptionalAlternative(true)
	for step := range 3 {
		switch step {
		case 1:
			store.Seed(keys.Upcoming, "["+second+"]")
			p := c.products["B0GT2KKGD7"]
			p.Editions = p.Editions[1:]
			c.products["B0GT2KKGD7"] = p
		case 2:
			store.Seed(keys.Upcoming, "[]")
			path = filepath.Join(t.TempDir(), "fresh.json")
		}
		r, out := testRunner(store, keys, c)
		r.journal = NewCandidateJournal(path)
		if err := r.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 {
			t.Fatalf("step %d: %v %v", step, err, out.messages)
		}
		if got := mustObject(t, store, keys.Notified); strings.Contains(got, "B0HH8R286V") != (step > 0) {
			t.Fatalf("step %d: %s", step, got)
		}
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" {
		t.Fatal(got)
	}
}

func TestPaperPreservesRemovedNotifiedAndUpcomingRecords(t *testing.T) {
	const source = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`
	for _, removed := range []string{"notified", "both upcoming editions"} {
		t.Run(removed, func(t *testing.T) {
			s, k := checkFixtures()
			s.Seed(k.Paper, source)
			both := removed == "both upcoming editions"
			if both {
				s.Seed(k.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18"},{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18"}]`)
			}
			c := paperCatalogWithOptionalAlternative(both)
			path := filepath.Join(t.TempDir(), "candidates.json")
			r, _ := testRunner(s, k, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); err != nil || !strings.Contains(mustObject(t, s, k.Notified), "B0HN1P7RV5") {
				t.Fatal(err)
			}
			key := k.Upcoming
			if !both {
				key = k.Notified
				s.Seed(k.Paper, strings.Replace(source, "814", `814,"Memo":"edit"`, 1))
			}
			s.Seed(key, "[]")
			next, out := testRunner(s, k, c)
			next.journal = NewCandidateJournal(path)
			if err := next.Run(t.Context(), PaperToKindle); err != nil || mustObject(t, s, key) != "[]" || len(out.messages) > 0 {
				t.Fatalf("removed %s: %v %s %v", removed, err, mustObject(t, s, key), out.messages)
			}
		})
	}
}

func TestPaperDoesNotReinsertRemovedAlternativeAfterMovingToUpcoming(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	const alternative = `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":773}]`
	path := filepath.Join(t.TempDir(), "candidates.json")
	for step := range 4 {
		switch step {
		case 1:
			s.Seed(k.Upcoming, "[]")
			s.Seed(k.Unprocessed, alternative)
		case 2:
			s.Seed(k.Upcoming, alternative)
			s.Seed(k.Unprocessed, "[]")
		case 3:
			s.Seed(k.Upcoming, "[]")
		}
		r, out := testRunner(s, k, paperCatalogWithOptionalAlternative(true))
		r.journal = NewCandidateJournal(path)
		if err := r.Run(t.Context(), PaperToKindle); err != nil || (step == 0) != (len(out.messages) > 0) {
			t.Fatalf("step %d: %v %v", step, err, out.messages)
		}
	}
	if got := mustObject(t, s, k.Upcoming); got != "[]" {
		t.Fatal(got)
	}
}

func TestUpcomingReadFailureDoesNotUndoManualRemoval(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	s.Seed(k.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":773}]`)
	path := filepath.Join(t.TempDir(), "journal.json")
	f := &storeWithFailedUpcomingRead{ObjectStore: s, key: k.Upcoming, reads: 1}
	r, _ := testRunner(f, k, paperCatalogWithOptionalAlternative(false))
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), PaperToKindle); err == nil {
		t.Fatal("read failure expected")
	}
	s.Seed(k.Upcoming, "[]")
	next, out := testRunner(s, k, paperCatalogWithOptionalAlternative(false))
	next.journal = NewCandidateJournal(path)
	for range 2 {
		if err := next.Run(t.Context(), PaperToKindle); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustObject(t, s, k.Upcoming); got != "[]" || len(out.messages) > 0 {
		t.Errorf("upcoming=%s sends=%d", got, len(out.messages))
	}
}

func TestEditedPaperRequiresFreshAlternativeAfterRejectedWrite(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	path := filepath.Join(t.TempDir(), "journal.json")
	r, _ := testRunner(rejectUpcomingStore{ObjectStore: s}, k, paperCatalogWithOptionalAlternative(true))
	r.journal = NewCandidateJournal(path)
	if err := r.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatal(err)
	}
	s.Seed(k.Paper, strings.Replace(`[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`, "814", `814,"Memo":"edit"`, 1))
	s.Seed(k.Upcoming, `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
	next, _ := testRunner(s, k, paperCatalogWithOptionalAlternative(false))
	next.journal = NewCandidateJournal(path)
	var calls []string
	next.catalog = catalogBeforeProduct{testCatalog: paperCatalogWithOptionalAlternative(false), before: func(id string) { calls = append(calls, id) }}
	for range 2 {
		if err := next.Run(t.Context(), PaperToKindle); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls) == 0 {
		t.Fatal("edited paper was never rechecked")
	}
}

func TestPaperConflictReturnsAlternativeNotifiedFailure(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	const saved = `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
	catalog := paperCatalogWithOptionalAlternative(true)
	conflict := &storeBeforePut{
		ObjectStore: rejectedCandidateStore{ObjectStore: store, key: keys.Notified, asin: "B0HH8R286V"},
		key:         keys.Upcoming, run: func() { store.Seed(keys.Upcoming, saved) },
	}
	path := filepath.Join(t.TempDir(), "journal")
	first, out := testRunner(conflict, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrPreconditionFailed) || len(out.messages) != 0 || mustObject(t, store, keys.Notified) != "[]" {
		t.Fatal(err, out.messages, mustObject(t, store, keys.Notified))
	}
	last, out := testRunner(store, keys, catalog)
	last.journal = NewCandidateJournal(path)
	if err := last.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 || !strings.Contains(mustObject(t, store, keys.Notified), "B0HH8R286V") || mustObject(t, store, keys.Upcoming) != saved || len(last.journal.state.Pending) != 0 {
		t.Fatal(err, out.messages, last.journal.state.Pending)
	}
}

func TestPaperResumeRegistersSavedAlternativeWithoutNotification(t *testing.T) {
	for _, mode := range []string{"before restart", "during retry", "notified rejected"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			catalog := paperCatalogWithOptionalAlternative(true)
			path := filepath.Join(t.TempDir(), "candidates.json")
			first, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming}, keys, catalog)
			first.journal = NewCandidateJournal(path)
			if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrWriteRejected) {
				t.Fatal(err)
			}
			const saved = `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
			add := func() { store.Seed(keys.Upcoming, saved) }
			var source storage.ObjectStore = store
			if mode == "during retry" {
				source = &storeBeforePut{ObjectStore: store, key: keys.Upcoming, run: add}
			} else {
				add()
			}
			if mode == "notified rejected" {
				source = &failPutOnce{ObjectStore: store, key: keys.Notified}
			}
			for i := range 2 {
				runner, out := testRunner(source, keys, catalog)
				runner.journal = NewCandidateJournal(path)
				err := runner.Run(t.Context(), PaperToKindle)
				if len(out.messages) > 0 || mustObject(t, store, keys.Upcoming) != saved {
					t.Fatal(out.messages, mustObject(t, store, keys.Upcoming))
				}
				if i == 0 && mode == "notified rejected" {
					if !errors.Is(err, storage.ErrWriteRejected) {
						t.Fatal(err)
					}
				} else if err != nil || !strings.Contains(mustObject(t, store, keys.Notified), "B0HH8R286V") || len(runner.journal.state.Pending) > 0 {
					t.Fatal(err, mustObject(t, store, keys.Notified), runner.journal.state.Pending)
				}
				source = store
			}
		})
	}
}

func TestPaperConflictDoesNotReinsertPrimaryObservedDuringAlternativeLookup(t *testing.T) {
	const primary = `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":600}]`
	for _, final := range []string{"[]", `[{"ASIN":"B0ZZZZZZZZ","Title":"other"}]`, primary} {
		store, keys := checkFixtures()
		store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
		path := filepath.Join(t.TempDir(), "journal")
		catalog := paperCatalogWithOptionalAlternative(true)
		first, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming}, keys, catalog)
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrWriteRejected) {
			t.Fatal(err)
		}
		after := &storeAfterGet{ObjectStore: store, key: keys.Upcoming}
		after.run = func() {
			after.run = func() {
				store.Seed(keys.Upcoming, primary)
				after.run = func() { store.Seed(keys.Upcoming, final) }
			}
		}
		arm := &storeAfterGet{ObjectStore: after, key: keys.Paper}
		setup := after.run
		after.run = nil
		arm.run = func() { after.run = setup }
		runner, out := testRunner(arm, keys, catalog)
		runner.journal = NewCandidateJournal(path)
		err := runner.Run(t.Context(), PaperToKindle)
		got := mustObject(t, store, keys.Upcoming)
		if err != nil || len(out.messages) != 0 || got != final || strings.Contains(mustObject(t, store, keys.Notified), "B0HN1P7RV5") != (final == primary) {
			t.Fatal(err, out.messages, got)
		}
	}
}

func TestPaperRestartRemembersAlternativeReadAfterConflict(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	catalog := paperCatalogWithOptionalAlternative(true)
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Upcoming}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrWriteRejected) {
		t.Fatal(err)
	}
	after := &storeAfterGet{ObjectStore: store, key: keys.Upcoming}
	conflict := &storeBeforePut{ObjectStore: after, key: keys.Upcoming, run: func() {
		store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":773},{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
		after.run = func() { store.Seed(keys.Upcoming, "[]") }
	}}
	for _, source := range []storage.ObjectStore{conflict, store} {
		runner, out := testRunner(source, keys, catalog)
		runner.journal = NewCandidateJournal(path)
		if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 || mustObject(t, store, keys.Upcoming) != "[]" || strings.Contains(mustObject(t, store, keys.Notified), "B0HH8R286V") || !runner.journal.state.ObservedUpcoming["B0HH8R286V"] {
			t.Fatalf("error=%v messages=%v observed=%v", err, out.messages, runner.journal.state.ObservedUpcoming)
		}
	}
}

func TestPaperResumeDoesNotReinsertDeletedAlternative(t *testing.T) {
	for _, rejected := range []string{"Upcoming", "Notified"} {
		t.Run(rejected, func(t *testing.T) {
			s, k := checkFixtures()
			s.Seed(k.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			c := paperCatalogWithOptionalAlternative(true)
			path := filepath.Join(t.TempDir(), "candidates.json")
			key := k.Notified
			if rejected == "Upcoming" {
				key = k.Upcoming
			}
			r, out := testRunner(&failPutOnce{ObjectStore: s, key: key}, k, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); !errors.Is(err, storage.ErrWriteRejected) || len(out.messages) > 0 {
				t.Fatal(err, out.messages)
			}
			initial, ok := r.journal.state.Pending["B0HN1P7RV5"]
			if !ok || initial.UpcomingSaved != (rejected == "Notified") {
				t.Fatal(initial)
			}
			s.Seed(k.Upcoming, `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
			deleted := false
			wrapper := &storeAfterGet{ObjectStore: s, key: k.Upcoming, run: func() { deleted = true; s.Seed(k.Upcoming, "[]") }}
			r, out = testRunner(wrapper, k, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); err != nil || !deleted || len(out.messages) > 0 || mustObject(t, s, k.Upcoming) != "[]" {
				t.Fatal(err, deleted, out.messages)
			}
			r, out = testRunner(s, k, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); err != nil {
				t.Fatal(err)
			}
			got := mustObject(t, s, k.Upcoming)
			if strings.Contains(got, "B0HH8R286V") || strings.Contains(mustObject(t, s, k.Notified), "B0HH8R286V") || strings.Contains(strings.Join(out.messages, ""), "B0HH8R286V") {
				t.Error(got, out.messages)
			}
		})
	}
}

func TestPaperDoesNotReinsertAlternativeRemovedWhileCheckingNotifiedPrimary(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "edition lookup", true: "queue"}[cached], func(t *testing.T) {
			s, k := checkFixtures()
			s.Seed(k.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
			path := filepath.Join(t.TempDir(), "candidates.json")
			if cached {
				s.Seed(k.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":773}]`)
				initial, _ := testRunner(s, k, paperCatalogWithOptionalAlternative(true))
				initial.journal = NewCandidateJournal(path)
				if err := initial.Run(t.Context(), PaperToKindle); err != nil || initial.journal.state.PaperMatches["B0GT2KKGD7"].KindleASIN != "B0HN1P7RV5" {
					t.Fatal(err)
				}
			} else {
				s.Seed(k.Notified, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18","CurrentPrice":773}]`)
			}
			s.Seed(k.Upcoming, `[{"ASIN":"B0HH8R286V","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
			c := paperCatalogWithOptionalAlternative(true)
			wrapper := &storeAfterGet{ObjectStore: s, key: k.Upcoming, run: func() { s.Seed(k.Upcoming, "[]") }}
			r, out := testRunner(wrapper, k, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), PaperToKindle); err != nil {
				t.Fatal(err)
			}
			if got := mustObject(t, s, k.Upcoming); got != "[]" || len(out.messages) > 0 || strings.Contains(mustObject(t, s, k.Notified), "B0HH8R286V") {
				t.Error(got, out.messages)
			}
		})
	}
}

func TestPaperDoesNotReinsertEditionRemovedWhileCheckingSavedState(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","Title":"保存済み","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
	hit := sampleKindleHit()
	catalog := confirmedHitCatalog(hit)
	catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
		Editions: []amazon.Edition{hit.Edition}}
	wrapped := &storeAfterGet{ObjectStore: store, key: keys.Upcoming}
	runner, out := testRunner(wrapped, keys, catalog)
	path := filepath.Join(t.TempDir(), "candidates.json")
	runner.journal = NewCandidateJournal(path)
	runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(asin string) {
		if asin == hit.ASIN {
			wrapped.run = func() { store.Seed(keys.Upcoming, "[]") }
		}
	}}
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
		mustObject(t, store, keys.Upcoming) != "[]" || mustObject(t, store, keys.Notified) != "[]" ||
		!strings.Contains(out.published["paper"], "合計 1冊") {
		t.Fatalf("run error=%v notifications=%v Gist=%q", err, out.messages, out.published["paper"])
	}
	restarted, out := testRunner(store, keys, catalog)
	restarted.journal = NewCandidateJournal(path)
	if err := restarted.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
		mustObject(t, store, keys.Upcoming) != "[]" || mustObject(t, store, keys.Notified) != "[]" ||
		!strings.Contains(out.published["paper"], "合計 1冊") {
		t.Fatalf("restart error=%v notifications=%v Gist=%q", err, out.messages, out.published["paper"])
	}
	if err := restarted.savePending(candidateWork{Kind: NewRelease, UpcomingRevision: "version:1", Notify: true,
		Kindle: storage.BookRecord{Book: book.KindleBook{ASIN: hit.ASIN}}, Author: hit.Authors[0],
	}); err != nil {
		t.Fatal(err)
	}
	restarted.now = func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }
	if err := restarted.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 ||
		len(restarted.journal.state.Pending) != 0 || mustObject(t, store, keys.Upcoming) != "[]" {
		t.Fatalf("expired candidate after manual deletion: error=%v notifications=%v pending=%+v", err, out.messages, restarted.journal.state.Pending)
	}
}

func TestTrackedEditionDoesNotCreateAnotherUpcomingOrNotification(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18","CurrentPrice":814}]`)
	hit := sampleKindleHit()
	store.Seed(keys.Unprocessed, `[{"ASIN":"B0HN1P7RV5","Title":"手動で追跡済み","ReleaseDate":"2026-12-18"}]`)
	catalog := confirmedHitCatalog(hit)
	catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"},
		Editions: []amazon.Edition{hit.Edition}}
	runner, out := testRunner(store, keys, catalog)
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(out.messages) != 0 ||
		mustObject(t, store, keys.Upcoming) != "[]" || mustObject(t, store, keys.Notified) != "[]" ||
		!strings.Contains(out.published["paper"], "合計 0冊") {
		t.Fatalf("run error=%v notifications=%v Gist=%q", err, out.messages, out.published["paper"])
	}
}

func TestPaperAndKindleMovedToSameDateButNewPriceIsUnavailable(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const moved = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-21T00:00:00Z","CurrentPrice":814}]`
	const original = `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: "2026-12-21"}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	runner, _ := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	source, exists, err := runner.paper.Record(t.Context(), asin)
	if err != nil || !exists {
		t.Fatalf("paper exists=%v error=%v", exists, err)
	}
	matched := book.KindleBook{ASIN: kindle.ASIN, ReleaseDate: source.Book.ReleaseDate}
	if err := runner.rememberPaperMatch(source, nil, matched); err != nil {
		t.Fatal(err)
	}
	store.Seed(keys.Paper, moved)
	if err := runner.checkPaperBook(t.Context(), asin); err == nil || !strings.Contains(err.Error(), "purchase price unavailable") {
		t.Fatalf("check error=%v", err)
	}
	if _, exists := runner.journal.state.PaperMatches[asin]; exists {
		t.Fatal("stale edition match survived")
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

func TestPaperPriceFillKeepsConflictingRowsAndContinuesConversion(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[
		{"ASIN":"B0GT2KKGD7","Title":"先頭の紙","ReleaseDate":"2026-12-18T00:00:00Z"},
		{"ASIN":"B0GT2KKGD7","Title":"別の題名","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"手動"}
	]`)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paperPrice := 814
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, PriceYen: &paperPrice, Editions: []amazon.Edition{kindle.Edition}}
	runner, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	if err := runner.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	rows, err := runner.paper.Records(t.Context())
	if err != nil || len(rows) != 2 || rows[0].Book.CurrentPrice.Yen() != 814 || rows[1].Book.CurrentPrice.Valid() ||
		string(rows[1].Extra["Memo"]) != `"手動"` || len(out.messages) != 1 {
		t.Fatalf("rows=%+v error=%v notifications=%v", rows, err, out.messages)
	}
}

func TestPaperPriceFillUsesMergedSnapshotInSameRun(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[
		{"ASIN":"B0GT2KKGD7","Title":"作品","ReleaseDate":"2026-12-18T00:00:00Z"},
		{"ASIN":"B0GT2KKGD7","Title":"作品","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"keep\u0026edit"}
	]`)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	price := 814
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, PriceYen: &price, Editions: []amazon.Edition{kindle.Edition}}
	runner, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}})
	err := runner.Run(t.Context(), PaperToKindle)
	rows, readErr := runner.paper.Records(t.Context())
	if err != nil || readErr != nil || len(rows) != 1 || rows[0].Book.CurrentPrice.Yen() != 814 ||
		string(rows[0].Extra["Memo"]) != `"keep&edit"` || len(out.messages) != 1 {
		t.Fatalf("rows=%+v error=%v read error=%v notifications=%v", rows, err, readErr, out.messages)
	}
	if body := out.published["paper"]; !strings.Contains(body, "合計 0冊") {
		t.Fatalf("matched paper remains in waiting Gist: %s", body)
	}
}

func TestPaperMatchRechecksEditToLaterDuplicate(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	const original = `[
		{"ASIN":"B0GT2KKGD7","Title":"作品","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814},
		{"ASIN":"B0GT2KKGD7","Title":"手動の題名","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"original"}
	]`
	store.Seed(keys.Paper, original)
	hit := sampleKindleHit()
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{asin: paper, kindle.ASIN: kindle}}
	runner, out := testRunner(store, keys, catalog)
	var lookups []string
	duringLookup := strings.Replace(original, `"Memo":"original"`, `"Memo":"during lookup"`, 1)
	runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(id string) {
		lookups = append(lookups, id)
		if id == kindle.ASIN && len(out.messages) == 0 {
			store.Seed(keys.Paper, duringLookup)
		}
	}}
	if err := runner.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	lookups = nil
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || !slices.Equal(lookups, []string{asin, kindle.ASIN}) ||
		mustObject(t, store, keys.Paper) != duringLookup || len(out.messages) != 1 {
		t.Fatalf("mid-lookup edit error=%v lookups=%v paper=%s messages=%v", err, lookups, mustObject(t, store, keys.Paper), out.messages)
	}
	lookups = nil
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || len(lookups) != 0 ||
		!strings.Contains(out.published["paper"], "合計 0冊") {
		t.Fatalf("unchanged error=%v lookups=%v Gist=%q", err, lookups, out.published["paper"])
	}
	edited := strings.Replace(original, `"Memo":"original"`, `"Memo":"edited"`, 1)
	store.Seed(keys.Paper, edited)
	if err := runner.Run(t.Context(), PaperToKindle); err != nil || !slices.Equal(lookups, []string{asin, kindle.ASIN}) ||
		mustObject(t, store, keys.Paper) != edited {
		t.Fatalf("edited error=%v lookups=%v paper=%s", err, lookups, mustObject(t, store, keys.Paper))
	}
}

func TestPaperCandidateDoesNotNotifyForExistingUpcoming(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z"}]`)
	store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"existing"}]`)
	kindle := amazon.Product{Edition: hit.Edition, Title: hit.Title, ReleaseDate: hit.ReleaseDate, PriceYen: hit.PriceYen}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: "B0GT2KKGD7", Format: "paper"}, Editions: []amazon.Edition{kindle.Edition}}
	catalog := testCatalog{products: map[string]amazon.Product{paper.ASIN: paper, kindle.ASIN: kindle}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	store.Seed(keys.Unprocessed, mustObject(t, store, keys.Upcoming))
	store.Seed(keys.Upcoming, "[]")
	initial, _ := testRunner(store, keys, catalog)
	initial.journal = NewCandidateJournal(path)
	if err := initial.Run(t.Context(), PaperToKindle); err != nil || initial.journal.state.PaperMatches[paper.ASIN].KindleASIN != hit.ASIN {
		t.Fatalf("initial match failed: %v", err)
	}
	store.Seed(keys.Upcoming, mustObject(t, store, keys.Unprocessed))
	store.Seed(keys.Unprocessed, "[]")
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"edited"}]`)
	first, out := testRunner(store, keys, catalog)
	first.journal = NewCandidateJournal(path)
	syncErr := errors.New("directory sync failed")
	first.journal.syncDir = func(string) error { return syncErr }
	if err := first.Run(t.Context(), PaperToKindle); !errors.Is(err, syncErr) || len(out.messages) != 0 {
		t.Fatalf("interrupted run: %v, %v", err, out.messages)
	}
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","Memo":"changed again"}]`)
	runner, outputs := testRunner(store, keys, catalog)
	runner.journal = NewCandidateJournal(path)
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
	if _, err := LoadConfig(t.Context(), store, keys.CheckerConfig, Sale); err == nil {
		t.Fatal("sale accepted an invalid sale threshold")
	}
	settings, err := LoadConfig(t.Context(), store, keys.CheckerConfig, NewRelease)
	if err != nil || Enabled(settings, NewRelease) {
		t.Fatalf("settings=%+v error=%v", settings, err)
	}
	store.Seed(keys.CheckerConfig, `{"NewReleaseChecker":{"Enabled":true,"GistID":"authors","GistFilename":"authors.md","MinPrice":221},"PaperToKindleChecker":{"GistID":77}}`)
	settings, err = LoadConfig(t.Context(), store, keys.CheckerConfig, NewRelease)
	if err != nil || !Enabled(settings, NewRelease) || settings.PaperGistError == nil {
		t.Fatalf("settings=%+v error=%v", settings, err)
	}
}

func TestSameDayRenameAfterNotification(t *testing.T) {
	for _, mode := range []string{"normal", "preexisting", "manual", "reverted", "automatic reversal", "other work restored", "other work restored with card", "other work restored without PUT", "other work restored during PUT"} {
		store, keys := checkFixtures()
		path := filepath.Join(t.TempDir(), "journal")
		hit := sampleKindleHit()
		const old = `{"Name":"篠浦知螺","LatestReleaseTitle":"旧作","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0JN1P7RV5","LatestReleaseDate":"2026-12-10","Memo":"second"}`
		if strings.HasPrefix(mode, "other work restored") {
			store.Seed(keys.Authors, `[{"Name":"篠浦知螺","Memo":"first"},`+old+"]")
		}
		if mode == "preexisting" {
			store.Seed(keys.Authors, `[{"Name":"篠浦知螺","LatestReleaseTitle":"新刊","LatestReleaseURL":"https://www.amazon.co.jp/dp/B0HN1P7RV5","LatestReleaseDate":"2026-12-18"}]`)
		}
		first, out := testRunner(store, keys, testCatalog{hits: map[string][]amazon.SearchHit{"kindle": {hit}}})
		first.journal = NewCandidateJournal(path)
		if err := first.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 1 {
			t.Fatal(err, out.messages)
		}
		hit.Title = "正式題名"
		want := hit.Title
		var target storage.ObjectStore = store
		if strings.HasPrefix(mode, "other work restored") {
			rows, err := storage.DecodeAuthors([]byte(mustObject(t, store, keys.Authors)))
			if err != nil || len(rows) != 2 {
				t.Fatal(err, rows)
			}
			body, err := storage.EncodeAuthors(rows[:1])
			if err != nil {
				t.Fatal(err)
			}
			if mode == "other work restored without PUT" {
				body = []byte(strings.Replace(string(body), sampleKindleHit().Title, hit.Title, 1))
			}
			restored := strings.Replace(old, "second", "edited", 1)
			if mode == "other work restored with card" {
				restored = strings.Replace(restored, "https://www.amazon.co.jp/dp/B0JN1P7RV5", "", 1)
			}
			edit := func() {
				store.Seed(keys.Authors, strings.TrimSuffix(strings.TrimSpace(string(body)), "]")+","+restored+"]")
			}
			if mode == "other work restored during PUT" {
				target = &storeBeforePut{ObjectStore: store, key: keys.Authors, run: edit}
			} else {
				edit()
			}
		}
		if mode == "reverted" || mode == "automatic reversal" {
			original := mustObject(t, store, keys.Authors)
			intermediate := hit
			intermediate.Title = "訂正版"
			c := confirmedHitCatalog(intermediate)
			c.hits = map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}}
			r, _ := testRunner(store, keys, c)
			r.journal = NewCandidateJournal(path)
			if err := r.Run(t.Context(), NewRelease); err != nil || !strings.Contains(mustObject(t, store, keys.Authors), intermediate.Title) {
				t.Fatal(err)
			}
			if mode == "reverted" {
				store.Seed(keys.Authors, original)
				want = sampleKindleHit().Title
			} else {
				back := confirmedHitCatalog(sampleKindleHit())
				back.hits = c.hits
				r, _ = testRunner(store, keys, back)
				r.journal = NewCandidateJournal(path)
				if err := r.Run(t.Context(), NewRelease); err != nil || !strings.Contains(mustObject(t, store, keys.Authors), sampleKindleHit().Title) {
					t.Fatal(err)
				}
			}
		}
		if mode == "manual" {
			want = "手動題名"
			store.Seed(keys.Authors, strings.Replace(mustObject(t, store, keys.Authors), sampleKindleHit().Title, want, 1))
		}
		c := confirmedHitCatalog(hit)
		c.hits = map[string][]amazon.SearchHit{"books": {{Edition: hit.Edition, LinkedEdition: true}}}
		if mode == "other work restored with card" {
			c.hits["kindle"] = []amazon.SearchHit{sampleKindleHit()}
		}
		for range 2 {
			next, out := testRunner(target, keys, c)
			next.journal = NewCandidateJournal(path)
			if err := next.Run(t.Context(), NewRelease); err != nil || len(out.messages) != 0 || !strings.Contains(mustObject(t, store, keys.Authors), want) {
				t.Fatal(mode, err, out.messages, mustObject(t, store, keys.Authors))
			}
			if strings.HasPrefix(mode, "other work restored") && !strings.Contains(mustObject(t, store, keys.Authors), "旧作") {
				t.Fatal("manual reversal lost")
			}
		}
	}
}

func TestResolveRestoreByIDWhenAnotherAuthorIsRestored(t *testing.T) {
	for _, mode := range []string{"visible before B", "visible after B timeout"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			store.Seed(keys.Authors, `[{"Name":"A"},{"Name":"B"}]`)
			path := filepath.Join(t.TempDir(), "journal")
			delayed := &delayedAuthorRestore{ObjectStore: store}
			r, _ := testRunner(delayed, keys, testCatalog{})
			r.journal = NewCandidateJournal(path)
			history := make(map[string][]storage.AuthorReleaseWrite)
			for _, author := range []string{"A", "B"} {
				_, _, err := r.authors.ApplyAuthorRelease(t.Context(), author, storage.AuthorRelease{Title: "new", Date: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)}, storage.AuthorReleaseUpdate{
					RecordWrites: func(writes []storage.AuthorReleaseWrite) (func(error) error, error) {
						history[author] = writes
						return nil, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := r.journal.update(func(s *candidateState) { s.RejectedContributors["book"] = history }); err != nil {
				t.Fatal(err)
			}
			if err := r.restoreRejectedAuthor(t.Context(), "A"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			body, opts := delayed.body, delayed.options
			if err := r.restoreRejectedAuthor(t.Context(), "A"); err != nil || delayed.options.RestoreID != opts.RestoreID {
				t.Fatal("ambiguous PUT was retried", err)
			}
			if mode == "visible after B timeout" {
				if err := r.restoreRejectedAuthor(t.Context(), "B"); !errors.Is(err, context.DeadlineExceeded) || len(r.journal.state.RestoreAttempts) != 2 {
					t.Fatal(err, r.journal.state.RestoreAttempts)
				}
			}
			if err := store.Put(t.Context(), keys.Authors, body, opts); err != nil {
				t.Fatal(err)
			}
			next, _ := testRunner(store, keys, testCatalog{})
			next.journal = NewCandidateJournal(path)
			if err := next.journal.load(); err != nil {
				t.Fatal(err)
			}
			if err := next.restoreRejectedAuthor(t.Context(), "B"); err != nil {
				t.Fatal(err)
			}
			if _, ok := next.journal.state.RestoreAttempts[opts.RestoreID]; ok {
				t.Fatal("receipt for A was ignored")
			}
			if rev, ok := next.journal.state.ConsumedAuthorRestores["A"][history["A"][0].After]; !ok || rev != "" {
				t.Fatal("missing confirmation for A", rev)
			}
			if mode == "visible after B timeout" {
				if _, ok := next.journal.state.RestoreAttempts[delayed.options.RestoreID]; !ok {
					t.Fatal("unconfirmed B was dropped")
				}
			} else if strings.Contains(mustObject(t, store, keys.Authors), "new") {
				t.Fatal("B not restored")
			}
		})
	}
}

func TestReaffirmSameDayRename(t *testing.T) {
	s, k := checkFixtures()
	s.Seed(k.Authors, `[{"Name":"A","LatestReleaseTitle":"Old","LatestReleaseDate":"2026-12-01"},{"Name":"B"}]`)
	p := t.TempDir() + "/journal"
	h := sampleKindleHit()
	for i, a := range []string{"A", "B", "A"} {
		h.Authors = []string{a}
		var target storage.ObjectStore = rejectUpcomingStore{ObjectStore: s}
		if i == 2 {
			h.Title = "正式題名"
			target = s
		}
		c := confirmedHitCatalog(h)
		if i == 0 {
			c.hits = map[string][]amazon.SearchHit{"kindle": {h}}
		}
		r, o := testRunner(target, k, c)
		r.journal = NewCandidateJournal(p)
		err := r.Run(t.Context(), NewRelease)
		if i < 2 && !errors.Is(err, storage.ErrWriteRejected) || i == 2 && err != nil {
			t.Fatal(err)
		}
		got := mustObject(t, s, k.Authors)
		if i == 2 && len(o.messages) != 1 {
			t.Fatal(o.messages)
		}
		if i == 2 && !strings.Contains(got, h.Title) {
			t.Fatal("missed title", mustObject(t, s, k.Upcoming))
		}
	}
}
