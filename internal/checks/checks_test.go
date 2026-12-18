package checks

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/config"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

type testCatalog struct {
	products   map[string]amazon.Product
	hits       map[string][]amazon.SearchHit
	authorHits map[string]map[string][]amazon.SearchHit
}

func (c testCatalog) Product(_ context.Context, asin string) (amazon.Product, error) {
	product, ok := c.products[asin]
	if !ok {
		return amazon.Product{}, errors.New("missing test product " + asin)
	}
	return product, nil
}

func (c testCatalog) Search(_ context.Context, author, scope string) ([]amazon.SearchHit, error) {
	if c.authorHits != nil {
		return c.authorHits[author][scope], nil
	}
	return c.hits[scope], nil
}

type testOutputs struct {
	published map[string]string
	messages  []string
}

func (o *testOutputs) Notify(_ context.Context, message string) error {
	o.messages = append(o.messages, message)
	return nil
}

func (o *testOutputs) Update(_ context.Context, id, _, markdown string) error {
	o.published[id] = markdown
	return nil
}

func checkFixtures() (*storage.MemStore, Keys) {
	store := storage.NewMemStore()
	keys := ObjectKeys()
	for _, key := range []string{keys.Notified, keys.Upcoming, keys.Paper, keys.Unprocessed} {
		store.Seed(key, "[]")
	}
	store.Seed(keys.Authors, `[{"Name":"篠浦知螺","URL":"https://www.amazon.co.jp/dp/4040765451","Custom":"keep"}]`)
	return store, keys
}

func testRunner(store storage.ObjectStore, keys Keys, catalog testCatalog) (*Runner, *testOutputs) {
	outputs := &testOutputs{published: make(map[string]string)}
	settings := config.CheckerConfigs{
		SaleChecker: config.SaleCheckerConfig{Enabled: true, GistID: "sale", GistFilename: "sale.md",
			SaleThreshold: 120, PointPercent: 25, PriceChangeAmount: 100},
		NewReleaseChecker: config.NewReleaseCheckerConfig{Enabled: true, GistID: "author",
			GistFilename: "author.md", MinPrice: 221},
		PaperToKindleChecker: config.PaperToKindleCheckerConfig{Enabled: true, GistID: "paper", GistFilename: "paper.md"},
	}
	runner := New(store, keys, catalog, settings, []string{"除外"}, outputs, outputs, "test-22",
		slog.New(slog.NewTextHandler(io.Discard, nil)), NewCandidateJournal(""))
	runner.now = func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }
	return runner, outputs
}

func mustObject(t *testing.T, store storage.ObjectStore, key string) string {
	t.Helper()
	object, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return string(object.Body)
}

func TestSaleUpdatesOnlyTrackedPriceHistoryAndPublishesSale(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Unprocessed, `[{"ASIN":"B08VW446VD","Title":"作品","ReleaseDate":"2026-08-01T00:00:00Z","CurrentPrice":660,"MaxPrice":660,"CreatedAt":"2026-08-01T00:00:00Z","URL":"https://www.amazon.co.jp/dp/B08VW446VD?tag=a&ref=b","Custom":true}]`)
	store.Seed(keys.Upcoming, `[{"ASIN":"B0HN1P7RV5","Title":"未承認"}]`)
	price := 99
	runner, outputs := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{
		"B08VW446VD": {Edition: amazon.Edition{ASIN: "B08VW446VD", Format: "kindle"}, PriceYen: &price},
	}})
	if err := runner.Run(context.Background(), Sale); err != nil {
		t.Fatal(err)
	}
	got := mustObject(t, store, keys.Unprocessed)
	for _, value := range []string{`"CurrentPrice": 99`, `"MaxPrice": 660`, `"Custom": true`, `tag=a&ref=b`, `"CreatedAt": "2026-08-01T00:00:00Z"`} {
		if !strings.Contains(got, value) {
			t.Errorf("S3 book missing %s: %s", value, got)
		}
	}
	if strings.Contains(got, "B0HN1P7RV5") || !strings.Contains(mustObject(t, store, keys.Upcoming), "B0HN1P7RV5") ||
		len(outputs.messages) != 1 || !strings.Contains(outputs.messages[0], "561円") ||
		!strings.Contains(outputs.published["sale"], "99円") {
		t.Fatalf("sale outputs = %+v", outputs)
	}
}

func TestSaleUsesPreviousPriceWhenMaxPriceIsMissing(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B08VW446VD"
	store.Seed(keys.Unprocessed, `[{"ASIN":"B08VW446VD","Title":"作品","CurrentPrice":660}]`)
	price := 400
	runner, out := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{
		asin: {Edition: amazon.Edition{ASIN: asin, Format: "kindle"}, PriceYen: &price},
	}})
	runner.config.SaleChecker.PriceChangeAmount = 300
	if err := runner.Run(t.Context(), Sale); err != nil {
		t.Fatal(err)
	}
	if len(out.messages) != 1 || !strings.Contains(out.messages[0], "260円") {
		t.Fatalf("notifications=%v", out.messages)
	}
}

func TestNewReleaseRequiresConfirmedAuthor(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	catalog := confirmedHitCatalog(hit)
	product := catalog.products[hit.ASIN]
	product.Authors = []string{"別の著者"}
	catalog.products[hit.ASIN] = product
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
	runner, out := testRunner(store, keys, catalog)
	before := mustObject(t, store, keys.Authors)
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Authors); got != before || mustObject(t, store, keys.Upcoming) != "[]" || len(out.messages) != 0 {
		t.Fatalf("authors=%s notifications=%v", got, out.messages)
	}
}

func TestNewReleaseSkipsRemovedAuthorOnResume(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	catalog := confirmedHitCatalog(hit)
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
	runner, out := testRunner(&failPutOnce{ObjectStore: store, key: keys.Notified}, keys, catalog)
	if err := runner.Run(t.Context(), NewRelease); err == nil {
		t.Fatal("missing Notified write error")
	}
	store.Seed(keys.Authors, "[]")
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Notified); got != "[]" || len(out.messages) != 0 || len(runner.journal.state.Pending) != 0 {
		t.Fatalf("notified=%s messages=%v pending=%v", got, out.messages, runner.journal.state.Pending)
	}
}

func TestNewReleaseDoesNotQueueKindleOnReleaseDayInJST(t *testing.T) {
	store, keys := checkFixtures()
	hit := sampleKindleHit()
	catalog := confirmedHitCatalog(hit)
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
	runner, out := testRunner(store, keys, catalog)
	runner.now = func() time.Time { return time.Date(2026, 12, 18, 0, 0, 0, 0, jst) }
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" || len(out.messages) != 0 ||
		!strings.Contains(mustObject(t, store, keys.Authors), `"LatestReleaseDate": "2026-12-18T00:00:00Z"`) {
		t.Fatalf("upcoming=%s notifications=%v", got, out.messages)
	}
}

func TestNewReleaseChecksBooksBeyondFirstTenResults(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0GT2KKGD7"
	paper := amazon.Product{
		Edition: amazon.Edition{ASIN: asin, Format: "paper"}, Title: "紙の新刊",
		Authors: []string{"篠浦知螺"}, ReleaseDate: "2026-12-18",
	}
	runner, out := testRunner(store, keys, testCatalog{
		products: map[string]amazon.Product{asin: paper},
		hits:     map[string][]amazon.SearchHit{"books": {{Edition: paper.Edition, Title: paper.Title, Position: 11}}},
	})
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); !strings.Contains(got, asin) || len(out.messages) != 0 {
		t.Fatalf("paper=%s notifications=%v", got, out.messages)
	}
}

func TestNewReleaseUsesBothSearchDepartmentsAndPreservesS3Contracts(t *testing.T) {
	store, keys := checkFixtures()
	price := 773
	authors := []string{"篠浦 知螺"}
	kindle := amazon.SearchHit{
		Edition: amazon.Edition{ASIN: "B0HN1P7RV5", Format: "kindle"},
		Title:   "新刊", Authors: authors, ReleaseDate: "2026-12-18", PriceYen: &price,
	}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: "B0GT2KKGD7", Format: "paper"},
		Title: "紙の本", Authors: authors, ReleaseDate: "2026-12-12"}
	catalog := confirmedHitCatalog(kindle)
	catalog.products[paper.ASIN] = paper
	catalog.hits = map[string][]amazon.SearchHit{
		"kindle": {kindle},
		"books":  {kindle, {Edition: paper.Edition, Title: paper.Title, Authors: authors}},
	}
	runner, outputs := testRunner(store, keys, catalog)
	for range 2 {
		if err := runner.Run(context.Background(), NewRelease); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{keys.Notified, keys.Upcoming} {
		body := mustObject(t, store, key)
		if !strings.Contains(body, kindle.ASIN) || strings.Contains(body, paper.ASIN) {
			t.Errorf("unexpected %s: %s", key, body)
		}
	}
	if body := mustObject(t, store, keys.Paper); !strings.Contains(body, paper.ASIN) || !strings.Contains(body, `"CurrentPrice": 0`) {
		t.Errorf("paper candidate not saved: %s", body)
	}
	authorBody := mustObject(t, store, keys.Authors)
	if !strings.Contains(authorBody, `"Custom": "keep"`) || !strings.Contains(authorBody, kindle.ASIN) ||
		strings.Contains(authorBody, "tag=") || len(outputs.messages) != 1 || len(outputs.published) != 2 {
		t.Errorf("wrong authors or outputs: %s, %+v", authorBody, outputs)
	}
	if got := mustObject(t, store, keys.Unprocessed); got != "[]" {
		t.Errorf("unprocessed changed: %s", got)
	}
}

func TestNewReleaseKeepsManuallyRemovedUpcomingCandidateRemoved(t *testing.T) {
	store, keys := checkFixtures()
	price := 773
	const asin = "B0HN1P7RV5"
	hit := amazon.SearchHit{Edition: amazon.Edition{ASIN: asin, Format: "kindle"},
		Title: "新刊", Authors: []string{"篠浦知螺"}, ReleaseDate: "2026-12-18", PriceYen: &price}
	catalog := confirmedHitCatalog(hit)
	catalog.hits = map[string][]amazon.SearchHit{"kindle": {hit}}
	runner, outputs := testRunner(store, keys, catalog)
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	store.Seed(keys.Upcoming, "[]")
	if err := runner.Run(t.Context(), NewRelease); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Upcoming); got != "[]" ||
		!strings.Contains(mustObject(t, store, keys.Notified), asin) || len(outputs.messages) != 1 {
		t.Fatalf("upcoming=%s outputs=%+v", got, outputs)
	}
}

type failPutOnce struct {
	storage.ObjectStore
	key    string
	failed bool
}

func (s *failPutOnce) Put(ctx context.Context, key string, data []byte, opts storage.PutOptions) error {
	if s.key == key && !s.failed {
		s.failed = true
		return errors.New("S3 PUT failed")
	}
	return s.ObjectStore.Put(ctx, key, data, opts)
}

func TestPaperConversionReconcilesPartialS3WriteAndKeepsSource(t *testing.T) {
	store, keys := checkFixtures()
	store.Seed(keys.Paper, `[{"ASIN":"B0GT2KKGD7","Title":"紙の本","ReleaseDate":"2026-12-18T00:00:00Z","CurrentPrice":0,"URL":"https://www.amazon.co.jp/dp/B0GT2KKGD7"}]`)
	paperPrice, kindlePrice := 814, 773
	kindle := amazon.Product{Edition: amazon.Edition{ASIN: "B0HH8R286V", Format: "kindle"},
		Title: "Kindle版", ReleaseDate: "2026-12-18", PriceYen: &kindlePrice}
	earlier := amazon.Product{Edition: amazon.Edition{ASIN: "B0HN1P7RV5", Format: "kindle"},
		Title: "別の版", ReleaseDate: "2026-12-17", PriceYen: &kindlePrice}
	paper := amazon.Product{Edition: amazon.Edition{ASIN: "B0GT2KKGD7", Format: "paper"},
		Title: "紙の本", PriceYen: &paperPrice, Editions: []amazon.Edition{earlier.Edition, kindle.Edition}}
	runner, outputs := testRunner(&failPutOnce{ObjectStore: store, key: keys.Notified}, keys,
		testCatalog{products: map[string]amazon.Product{paper.ASIN: paper, earlier.ASIN: earlier, kindle.ASIN: kindle}})
	if err := runner.Run(context.Background(), PaperToKindle); err == nil {
		t.Fatal("partial write succeeded")
	}
	if !strings.Contains(mustObject(t, store, keys.Paper), paper.ASIN) ||
		!strings.Contains(mustObject(t, store, keys.Upcoming), kindle.ASIN) ||
		strings.Contains(mustObject(t, store, keys.Notified), kindle.ASIN) || len(outputs.messages) != 0 {
		t.Fatalf("source or output state is wrong: %+v", outputs)
	}
	if err := runner.Run(context.Background(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); !strings.Contains(got, paper.ASIN) || !strings.Contains(got, `"CurrentPrice": 814`) {
		t.Errorf("paper source or its confirmed price missing: %s", got)
	}
	if content := mustObject(t, store, keys.Upcoming); !strings.Contains(content, kindle.ASIN) || strings.Contains(content, earlier.ASIN) ||
		!strings.Contains(mustObject(t, store, keys.Notified), kindle.ASIN) ||
		len(outputs.messages) != 1 || !slices.Contains(strings.Split(outputs.published["paper"], "\n"), "## 合計 0冊") {
		t.Errorf("retry outputs = %+v", outputs)
	}
}

func TestPaperCheckPreservesKindleEntryAndFinishes(t *testing.T) {
	store, keys := checkFixtures()
	const asin = "B0HVHKGLVX"
	record := `[{"ASIN":"B0HVHKGLVX","Title":"Kindle版"}]`
	store.Seed(keys.Paper, record)
	runner, outputs := testRunner(store, keys, testCatalog{products: map[string]amazon.Product{
		asin: {Edition: amazon.Edition{ASIN: asin, Format: "kindle"}},
	}})
	if err := runner.Run(t.Context(), PaperToKindle); err != nil {
		t.Fatal(err)
	}
	if got := mustObject(t, store, keys.Paper); got != record {
		t.Fatalf("paper list changed: %s", got)
	}
	if len(outputs.messages) != 0 {
		t.Fatalf("unexpected notifications: %v", outputs.messages)
	}
}
