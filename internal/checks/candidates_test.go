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

func TestSavedPaperEditionChecksContributorsBeforeUpdatingAuthor(t *testing.T) {
	store, keys := checkFixtures()
	const paperASIN = "B0GT2KKGD7"
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","ReleaseDate":"2026-12-18"}]`)
	store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","Title":"手動の題名","ReleaseDate":"2026-12-18","CurrentPrice":600}]`)
	hit := sampleKindleHit()
	catalog := confirmedHitCatalog(hit)
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
	product := catalog.products[hit.ASIN]
	product.Authors = []string{"別人"}
	catalog.products[hit.ASIN] = product
	catalog.products[paperASIN] = amazon.Product{Edition: amazon.Edition{ASIN: paperASIN, Format: "paper"}, Editions: []amazon.Edition{hit.Edition}}
	path := filepath.Join(t.TempDir(), "candidates.json")
	first, _ := testRunner(&failPutOnce{ObjectStore: store, key: keys.Notified}, keys, catalog)
	first.journal = NewCandidateJournal(path)
	if err := first.Run(t.Context(), PaperToKindle); err == nil {
		t.Fatal("missing Notified PUT error")
	}
	runner, out := testRunner(store, keys, catalog)
	runner.journal = NewCandidateJournal(path)
	before := mustObject(t, store, keys.Authors)
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Authors); got != before {
		t.Fatalf("wrong author updated: %s", got)
	}
	if err := runner.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Notified); !strings.Contains(got, "手動の題名") || len(out.messages) != 0 {
		t.Fatalf("notified=%s messages=%v", got, out.messages)
	}
}

func TestNewReleaseUpdatesTrackedCoauthorsAndNotifiesOnce(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者A", "作者B"}
	catalog := confirmedHitCatalog(hit)
	catalog.authorHits = map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {hit}}}
	runner, out := testRunner(store, keys, catalog)
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if body := mustObject(t, store, keys.Authors); strings.Count(body, hit.ASIN) != 2 || len(out.messages) != 1 {
		t.Fatalf("authors=%s messages=%v", body, out.messages)
	}
}

func TestNewReleaseUsesProductDateAndFetchesEachASINOnce(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	catalog := confirmedHitCatalog(hit)
	hit.ReleaseDate = "2026-12-01"
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}, "books": {{Edition: hit.Edition, LinkedEdition: true}}}
	runner, out := testRunner(store, keys, catalog)
	calls := 0
	runner.catalog = catalogBeforeProduct{testCatalog: catalog, before: func(string) { calls++ }}
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("product calls = %d", calls)
	}
	if got := mustObject(t, store, keys.Upcoming); !strings.Contains(got, "2026-12-18") || len(out.messages) != 1 {
		t.Fatalf("upcoming=%s messages=%v", got, out.messages)
	}
}

func TestNewReleaseUsesConfirmedContributorAcrossSearches(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者B"}
	catalog := confirmedHitCatalog(hit)
	hit.Title = "除外"
	catalog.authorHits = map[string]map[string][]amazon.SearchHit{
		"作者A": {"books": {{Edition: hit.Edition, LinkedEdition: true}}},
		"作者B": {"kindle": {hit}},
	}
	runner, out := testRunner(store, keys, catalog)
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if len(out.messages) != 1 || !strings.Contains(out.messages[0], "作者B") {
		t.Fatalf("messages=%v", out.messages)
	}
}

func TestNewReleaseResumesWithTrackedCoauthor(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Authors, `[{"Name":"作者A"},{"Name":"作者B"}]`)
	hit := sampleKindleHit()
	hit.Authors = []string{"作者A", "作者B"}
	catalog := confirmedHitCatalog(hit)
	catalog.authorHits = map[string]map[string][]amazon.SearchHit{"作者A": {"kindle": {hit}}}
	runner, out := testRunner(&failPutOnce{ObjectStore: store, key: keys.Notified}, keys, catalog)
	if err := runner.Run(t.Context(), NewRelease); err == nil || len(out.messages) != 0 {
		t.Fatalf("first run error=%v messages=%v", err, out.messages)
	}
	store.Seed(keys.Authors, `[{"Name":"作者B"}]`)
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Notified); !strings.Contains(got, hit.ASIN) || len(out.messages) != 1 ||
		!strings.Contains(out.messages[0], "作者B") || strings.Contains(out.messages[0], "作者A") {
		t.Fatalf("notified=%s messages=%v", got, out.messages)
	}
}
