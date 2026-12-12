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

func TestLaterProductDetailsUpdateAuthorsOfSeenRelease(t *testing.T) {
	for _, mode := range []string{"new card updates", "matched resumed author", "manual title"} {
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
			product := amazon.Product{
				Edition: hit.Edition, Title: "確認した題名", Authors: hit.Authors, ReleaseDate: "2026-12-21", PriceYen: hit.PriceYen,
			}
			catalog := testCatalog{
				products: map[string]amazon.Product{hit.ASIN: product},
				authorHits: map[string]map[string][]amazon.SearchHit{
					"作者A": {"kindle": {hit}}, "作者B": {"books": {{Edition: hit.Edition, LinkedEdition: true}}},
				},
			}
			runner, out := testRunner(store, keys, catalog)
			wantNotices := 0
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
			authors, err := runner.authors.Authors(t.Context())
			if err != nil || len(authors) != 2 {
				t.Fatalf("authors=%+v error=%v", authors, err)
			}
			for _, author := range authors {
				wantTitle, wantDate := product.Title, product.ReleaseDate
				if mode == "manual title" && author.Name == "作者A" {
					wantTitle, wantDate = title, hit.ReleaseDate
				}
				if author.LatestReleaseTitle != wantTitle || author.LatestReleaseDate.Format(time.DateOnly) != wantDate {
					t.Fatalf("unexpected later author update: %+v", author)
				}
			}
		})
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
	if err := resumed.RefreshGist(t.Context(), PaperToKindle); err != nil || !strings.Contains(out.published["paper"], "合計 0冊") {
		t.Fatalf("refresh error=%v Gist=%q", err, out.published["paper"])
	}
	if err := resumed.Run(t.Context(), PaperToKindle); err != nil || len(requests) != 0 || mustObject(t, store, keys.Paper) != original {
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
	if err := runner.RefreshGist(t.Context(), PaperToKindle); err != nil || !strings.Contains(out.published["paper"], "合計 1冊") {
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
			if err := runner.RefreshGist(t.Context(), PaperToKindle); err != nil || !strings.Contains(out.published["paper"], want) {
				t.Fatalf("refresh error=%v Gist=%q", err, out.published["paper"])
			}
		})
	}
}

func TestMatchingAlternativeKeepsExistingPaperMatchWithoutProofAgainstIt(t *testing.T) {
	for _, mode := range []string{"unclassified", "unknown product", "fetch failure"} {
		t.Run(mode, func(t *testing.T) {
			store, keys := checkFixtures()
			const paperASIN = "B0GT2KKGD7"
			store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":814}]`)
			prior := sampleKindleHit()
			alt := amazon.Edition{ASIN: "B0HH8R286V", Format: "kindle"}
			paper := amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{alt}}
			if mode == "unclassified" {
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
			if mode == "unclassified" {
				want = []string{paperASIN, alt.ASIN}
			}
			if got := runner.journal.state.PaperMatches[paperASIN]; got.KindleASIN != prior.ASIN || len(got.Alternatives) != 1 ||
				got.Alternatives[0].KindleASIN != alt.ASIN || !slices.Equal(lookups, want) {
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
		})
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
