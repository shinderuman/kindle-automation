package storage

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

var testNow = time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
var futureRelease = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
var pastRelease = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

func TestBookFileStore_UpdateOneBook_UpdatesAndKeepsExtra(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k", book.KindleBook{ASIN: "B0TARGET001", Title: "旧", CurrentPrice: book.NewPrice(700), MaxPrice: book.NewPrice(700)})
	store.Seed("k", `[{"ASIN":"B0TARGET001","Title":"旧","ReleaseDate":"2026-12-31T00:00:00Z","CurrentPrice":700,"MaxPrice":700,"URL":"","CreatedAt":"2026-01-01T00:00:00Z","Memo":"手動"}]`)

	s := NewBookFileStore(store, "k")
	applied, err := s.UpdateOneBook(context.Background(), "B0TARGET001", func(b book.KindleBook) book.KindleBook {
		b.Title = "新"
		return b
	})
	if err != nil {
		t.Fatalf("UpdateOneBook: %v", err)
	}
	if !applied {
		t.Fatal("applied = false, want true")
	}
	obj, _ := store.Get(context.Background(), "k")
	if !strings.Contains(string(obj.Body), "手動") {
		t.Errorf("unknown field Memo lost: %s", obj.Body)
	}
	if !strings.Contains(string(obj.Body), "新") {
		t.Errorf("title not updated: %s", obj.Body)
	}
}

func TestBookFileStore_UpdateOneBook_TargetRemoved(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k", book.KindleBook{ASIN: "B0KEEP000001"})
	s := NewBookFileStore(store, "k")

	applied, err := s.UpdateOneBook(context.Background(), "B0REMOVED001", func(b book.KindleBook) book.KindleBook {
		t.Fatal("update called for removed target")
		return b
	})
	if err != nil {
		t.Fatalf("UpdateOneBook: %v", err)
	}
	if applied {
		t.Errorf("applied = true, want false for removed target")
	}
}

func TestBookFileStore_Upsert_IdempotentAndMerges(t *testing.T) {
	store := NewMemStore()
	store.Seed("k", `[]`)
	s := NewBookFileStore(store, "k")
	first := book.KindleBook{ASIN: "B0FX3X569X", Title: "初版", ReleaseDate: futureRelease, CreatedAt: testNow}

	if err := s.Upsert(context.Background(), first); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	second := book.KindleBook{ASIN: "B0FX3X569X", Title: "改訂", ReleaseDate: futureRelease, CreatedAt: testNow}
	if err := s.Upsert(context.Background(), second); err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	records, _ := DecodeBooks(obj.Body)
	if len(records) != 1 {
		t.Fatalf("len = %d, want 1 (idempotent)", len(records))
	}
	if records[0].Book.Title != "改訂" {
		t.Errorf("title = %q, want 改訂 (merged)", records[0].Book.Title)
	}
}

func TestBookFileStore_Upsert_KeepsExtra(t *testing.T) {
	store := NewMemStore()
	store.Seed("k", `[{"ASIN":"B0FX3X569X","Title":"旧","ReleaseDate":"2026-12-31T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2026-01-01T00:00:00Z","Memo":"手動"}]`)
	s := NewBookFileStore(store, "k")

	if err := s.Upsert(context.Background(), book.KindleBook{ASIN: "B0FX3X569X", Title: "新", ReleaseDate: futureRelease, CreatedAt: testNow}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	body := string(obj.Body)
	if !strings.Contains(body, "手動") {
		t.Errorf("unknown field Memo lost on upsert: %s", body)
	}
	if !strings.Contains(body, "新") {
		t.Errorf("title not merged on upsert: %s", body)
	}
	records, _ := DecodeBooks(obj.Body)
	if len(records) != 1 {
		t.Errorf("len = %d, want 1 (idempotent)", len(records))
	}
}

func TestBookFileStore_Upsert_PreservesCreatedAt(t *testing.T) {
	store := NewMemStore()
	store.Seed("k", `[]`)
	s := NewBookFileStore(store, "k")
	original := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := book.KindleBook{ASIN: "B0FX3X569X", Title: "初版", ReleaseDate: futureRelease, CreatedAt: original}

	if err := s.Upsert(context.Background(), first); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	later := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	second := book.KindleBook{ASIN: "B0FX3X569X", Title: "改訂", ReleaseDate: futureRelease, CreatedAt: later}
	if err := s.Upsert(context.Background(), second); err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	records, _ := DecodeBooks(obj.Body)
	if len(records) != 1 {
		t.Fatalf("len = %d, want 1 (idempotent)", len(records))
	}
	if !records[0].Book.CreatedAt.Equal(original) {
		t.Errorf("CreatedAt = %v, want %v (preserved on update)", records[0].Book.CreatedAt, original)
	}
	if records[0].Book.Title != "改訂" {
		t.Errorf("title = %q, want 改訂 (merged)", records[0].Book.Title)
	}
}

func TestBookFileStore_Exists(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k", book.KindleBook{ASIN: "B0FX3X569X"})
	s := NewBookFileStore(store, "k")

	exists, err := s.Exists(context.Background(), "B0FX3X569X")
	if err != nil {
		t.Fatalf("Exists: %v", err)
	}
	if !exists {
		t.Errorf("Exists = false, want true")
	}
	exists, _ = s.Exists(context.Background(), "B0NOTFOUND01")
	if exists {
		t.Errorf("Exists for absent ASIN = true, want false")
	}
}

func TestBookFileStore_ApplyRetentionAndExists(t *testing.T) {
	store := NewMemStore()
	store.Seed("notified", `[
        {"ASIN":"B0FUTURE001","Title":"未来","ReleaseDate":"2026-12-31T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2026-01-01T00:00:00Z"},
        {"ASIN":"B0PAST000001","Title":"過去","ReleaseDate":"2020-01-01T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2020-01-01T00:00:00Z"}
    ]`)
	s := NewBookFileStore(store, "notified")

	exists, err := s.ApplyRetentionAndExists(context.Background(), "B0PAST000001", testNow)
	if err != nil {
		t.Fatalf("ApplyRetentionAndExists: %v", err)
	}
	if !exists {
		t.Errorf("過去分は処理開始時に存在する（alreadyNotified=true）")
	}

	obj, _ := store.Get(context.Background(), "notified")
	if strings.Contains(string(obj.Body), "B0PAST000001") {
		t.Errorf("過去分は保存期間適用で削除される: %s", obj.Body)
	}
	if !strings.Contains(string(obj.Body), "B0FUTURE001") {
		t.Errorf("将来分は残る: %s", obj.Body)
	}

	exists, _ = s.ApplyRetentionAndExists(context.Background(), "B0FUTURE001", testNow)
	if !exists {
		t.Errorf("将来分は存在する")
	}
}

func TestBookFileStore_Delete(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k", book.KindleBook{ASIN: "B0TARGET001"}, book.KindleBook{ASIN: "B0KEEP000001"})
	s := NewBookFileStore(store, "k")

	if err := s.Delete(context.Background(), "B0TARGET001"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	records, _ := DecodeBooks(obj.Body)
	if len(records) != 1 || records[0].Book.ASIN != "B0KEEP000001" {
		t.Errorf("delete failed: %+v", records)
	}
	if err := s.Delete(context.Background(), "B0TARGET001"); err != nil {
		t.Errorf("idempotent delete: %v", err)
	}
}

func TestBookFileStoreDoesNotDeleteAnEditedRecord(t *testing.T) {
	store := NewMemStore()
	store.Seed("paper", `[{"ASIN":"B0GT2KKGD7","Memo":"before"}]`)
	s := NewBookFileStore(store, "paper")
	checked, exists, err := s.Record(t.Context(), "B0GT2KKGD7")
	if err != nil || !exists {
		t.Fatalf("exists=%t error=%v", exists, err)
	}
	const edited = `[{"ASIN":"B0GT2KKGD7","Memo":"edited"}]`
	store.Seed("paper", edited)
	if err := s.DeleteIfUnchanged(t.Context(), checked); err == nil {
		t.Fatal("deleted a manually edited record")
	}
	obj, err := store.Get(t.Context(), "paper")
	if err != nil || string(obj.Body) != edited {
		t.Fatalf("paper=%s error=%v", obj.Body, err)
	}
}

func TestBookFileStore_Book(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k", book.KindleBook{ASIN: "B0FX3X569X", Title: "T"})
	s := NewBookFileStore(store, "k")

	b, ok, err := s.Book(context.Background(), "B0FX3X569X")
	if err != nil {
		t.Fatalf("Book: %v", err)
	}
	if !ok || b.Title != "T" {
		t.Errorf("Book = %+v ok=%v", b, ok)
	}
	_, ok, _ = s.Book(context.Background(), "B0NOTFOUND01")
	if ok {
		t.Errorf("absent ASIN should return ok=false")
	}
}

func TestBookFileStore_Book_MissingObjectErrors(t *testing.T) {
	s := NewBookFileStore(NewMemStore(), "k")
	_, ok, err := s.Book(context.Background(), "B0FX3X569X")
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("err = %v, want wrap of ErrObjectNotFound", err)
	}
	if ok {
		t.Errorf("ok = true, want false on missing object")
	}
}

func TestBookFileStore_Exists_MissingObjectErrors(t *testing.T) {
	s := NewBookFileStore(NewMemStore(), "k")
	exists, err := s.Exists(context.Background(), "B0FX3X569X")
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("err = %v, want wrap of ErrObjectNotFound", err)
	}
	if exists {
		t.Errorf("exists = true, want false on missing object")
	}
}

func TestBookFileStore_RetriesOnConflict(t *testing.T) {
	store := &flakyStore{MemStore: NewMemStore(), conflicts: 2, conflictKey: "k"}
	store.Seed("k", `[]`)
	s := NewBookFileStore(store, "k")

	if err := s.Upsert(context.Background(), book.KindleBook{ASIN: "B0FX3X569X", Title: "T", ReleaseDate: futureRelease, CreatedAt: testNow}); err != nil {
		t.Fatalf("Upsert with conflict: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	records, _ := DecodeBooks(obj.Body)
	if findBookIndex(records, "B0FX3X569X") == -1 {
		t.Errorf("B0FX3X569X not present after retry: %+v", records)
	}
}

func TestAuthorFileStore_UpdateLatestRelease(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[{"Name":"海李","URL":"u","LatestReleaseDate":"2025-01-01T00:00:00Z","LatestReleaseTitle":"旧作","LatestReleaseURL":"old"}]`)
	s := NewAuthorFileStore(store, "authors")

	changed, err := s.UpdateLatestRelease(context.Background(), "海李", futureRelease, "新作", "new-url")
	if err != nil {
		t.Fatalf("UpdateLatestRelease: %v", err)
	}
	if !changed {
		t.Errorf("changed = false, want true")
	}
	obj, _ := store.Get(context.Background(), "authors")
	if !strings.Contains(string(obj.Body), "新作") {
		t.Errorf("LatestReleaseTitle not updated: %s", obj.Body)
	}
	if !strings.Contains(string(obj.Body), "new-url") {
		t.Errorf("LatestReleaseURL not updated: %s", obj.Body)
	}
}

func TestAuthorReturnsFollowEachRowsOwnRestoreHistory(t *testing.T) {
	index := indexAuthorWrites([][]AuthorReleaseWrite{
		{
			{Before: "old", After: "x20", Superseded: true},
			{Before: "x20", After: "x23"},
			{Before: "other", After: "other20", Superseded: true},
			{Before: "other20", After: "other23"},
		},
		{
			{Before: "old", After: "y21", Superseded: true, Returned: []string{"old"}},
			{Before: "other", After: "another21", Superseded: true, Returned: []string{"other"}},
		},
	})
	if got := index.unrestoredAncestors(map[string]string{"x23": ""}, nil); got["old"] || !got["other"] {
		t.Fatal(got)
	}
	if got := index.unrestoredAncestors(map[string]string{"x23": "unconfirmed"}, nil); !got["old"] || !got["other"] {
		t.Fatal(got)
	}
}

func TestAuthorReleaseHistoryHandlesUnchangedRowsDuringMerge(t *testing.T) {
	for _, mode := range []string{"unchanged release", "unchanged digest"} {
		t.Run(mode, func(t *testing.T) {
			store := NewMemStore()
			const key = "authors"
			store.Seed(key, `[{"Name":"作者","LatestReleaseDate":"2026-12-01","LatestReleaseTitle":"旧作","Custom":"owned"}]`)
			authors := NewAuthorFileStore(store, key)
			original := AuthorRelease{Date: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), Title: "初回",
				URL: "https://www.amazon.co.jp/dp/B0HN1P7RV5"}
			var history []AuthorReleaseWrite
			apply := func(release AuthorRelease) {
				t.Helper()
				if _, _, err := authors.ApplyAuthorRelease(t.Context(), "作者", release, AuthorReleaseUpdate{History: history,
					RecordWrites: func(writes []AuthorReleaseWrite) (func(error) error, error) {
						history = append(history, writes...)
						return nil, nil
					}}); err != nil {
					t.Fatal(err)
				}
			}
			rows := func() []AuthorRecord {
				t.Helper()
				obj, err := store.Get(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				records, err := DecodeAuthors(obj.Body)
				if err != nil {
					t.Fatal(err)
				}
				return records
			}
			apply(original)
			manual := original
			manualRow := `[{"Name":"作者","Memo":"manual"}]`
			if mode == "unchanged digest" {
				manualRow = `[{"Name":"作者"}]`
			}
			other, err := DecodeAuthors([]byte(manualRow))
			if err != nil {
				t.Fatal(err)
			}
			body, err := EncodeAuthors(append(rows(), authorWithRelease(other[0], manual)))
			if err != nil {
				t.Fatal(err)
			}
			store.Seed(key, string(body))
			apply(manual)
			if mode == "unchanged digest" {
				if len(rows()) != 1 {
					t.Fatal("same-digest rows were not normalized")
				}
				corrected := manual
				corrected.Title = "題名訂正"
				apply(corrected)
			} else {
				if len(rows()) != 1 {
					t.Fatal("same-release rows were not normalized")
				}
				if err := authors.RestoreLatestRelease(t.Context(), "作者", history); err != nil {
					t.Fatal(err)
				}
			}
			current := rows()
			want := "旧作"
			if mode == "unchanged digest" {
				want = "題名訂正"
			}
			if len(current) != 2 || !slices.ContainsFunc(current, func(record AuthorRecord) bool {
				return string(record.Extra["Custom"]) == `"owned"` && record.Author.LatestReleaseTitle == want
			}) || !slices.ContainsFunc(current, func(record AuthorRecord) bool {
				return record.Extra["Custom"] == nil && record.Author.LatestReleaseTitle == manual.Title
			}) {
				t.Fatalf("author rows=%+v", current)
			}
		})
	}
}

func TestAuthorRestoreLeavesOtherAuthorsRowsSeparate(t *testing.T) {
	store := NewMemStore()
	const key = "authors"
	store.Seed(key, `[
		{"Name":"A","LatestReleaseDate":"2026-12-01","LatestReleaseTitle":"前の本"},
		{"Name":"B","LatestReleaseDate":"2026-12-25","LatestReleaseTitle":"別の本","Custom":"owned"},
		{"Name":"B","LatestReleaseDate":"2026-12-25","LatestReleaseTitle":"別の本","Memo":"manual"}
	]`)
	authors := NewAuthorFileStore(store, key)
	var history []AuthorReleaseWrite
	if _, _, err := authors.ApplyAuthorRelease(t.Context(), "A",
		AuthorRelease{Date: futureRelease, Title: "候補"}, AuthorReleaseUpdate{RecordWrites: func(writes []AuthorReleaseWrite) (func(error) error, error) {
			history = append(history, writes...)
			return nil, nil
		}}); err != nil {
		t.Fatal(err)
	}
	if err := authors.RestoreLatestRelease(t.Context(), "A", history); err != nil {
		t.Fatal(err)
	}
	body, err := store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := DecodeAuthors(body.Body)
	if err != nil || len(rows) != 3 || rows[2].Author.LatestReleaseTitle != "前の本" ||
		rows[0].Extra["Custom"] == nil || rows[0].Extra["Memo"] != nil || rows[1].Extra["Memo"] == nil ||
		rows[1].Extra["Custom"] != nil {
		t.Fatalf("author rows=%s error=%v", body.Body, err)
	}
}

func TestAuthorRestoreKeepsAnExactManualCopy(t *testing.T) {
	for _, normalized := range []bool{false, true} {
		mode := "without normalization"
		if normalized {
			mode = "after normalization"
		}
		t.Run(mode, func(t *testing.T) {
			store := NewMemStore()
			const key = "authors"
			store.Seed(key, `[{"Name":"作者","LatestReleaseDate":"2026-12-01","LatestReleaseTitle":"旧作","Custom":"keep"}]`)
			authors := NewAuthorFileStore(store, key)
			release := AuthorRelease{Date: futureRelease, Title: "候補", URL: "https://www.amazon.co.jp/dp/B0HN1P7RV5"}
			var history []AuthorReleaseWrite
			apply := func() {
				t.Helper()
				if _, _, err := authors.ApplyAuthorRelease(t.Context(), "作者", release, AuthorReleaseUpdate{History: history,
					RecordWrites: func(writes []AuthorReleaseWrite) (func(error) error, error) {
						history = append(history, writes...)
						return nil, nil
					}}); err != nil {
					t.Fatal(err)
				}
			}
			apply()
			copySource, err := store.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			records, err := DecodeAuthors(copySource.Body)
			if err != nil {
				t.Fatal(err)
			}
			body, err := EncodeAuthors(append(records, records[0]))
			if err != nil {
				t.Fatal(err)
			}
			store.Seed(key, string(body))
			if normalized {
				apply()
			}
			if err := authors.RestoreLatestRelease(t.Context(), "作者", history); err != nil {
				t.Fatal(err)
			}
			rows, err := authors.Authors(t.Context())
			if err != nil || len(rows) != 2 || rows[0].LatestReleaseTitle != release.Title || rows[1].LatestReleaseTitle != "旧作" {
				t.Fatalf("author rows=%+v error=%v", rows, err)
			}
		})
	}
}

func TestAuthorFileStoreReplacesInvalidDateWhenUpdatingLatestRelease(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[{"Name":"海李","LatestReleaseDate":"bad-date","LatestReleaseTitle":"旧作","Custom":true}]`)
	s := NewAuthorFileStore(store, "authors")
	changed, err := s.UpdateLatestRelease(t.Context(), "海李", futureRelease, "新作", "new-url")
	if err != nil || !changed {
		t.Fatalf("changed=%t error=%v", changed, err)
	}
	obj, err := store.Get(t.Context(), "authors")
	if err != nil {
		t.Fatal(err)
	}
	records, err := DecodeAuthors(obj.Body)
	if err != nil || len(records) != 1 || !records[0].Author.LatestReleaseDate.Equal(futureRelease) ||
		records[0].Author.LatestReleaseTitle != "新作" || records[0].Author.LatestReleaseURL != "new-url" || string(records[0].Extra["Custom"]) != "true" {
		t.Fatalf("authors=%s error=%v", obj.Body, err)
	}
}

func TestAuthorFileStore_NoChangeWhenOlder(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[{"Name":"海李","URL":"u","LatestReleaseDate":"2026-12-31T00:00:00Z","LatestReleaseTitle":"新作","LatestReleaseURL":"new"}]`)
	s := NewAuthorFileStore(store, "authors")

	changed, err := s.UpdateLatestRelease(context.Background(), "海李", pastRelease, "過去作", "old-url")
	if err != nil {
		t.Fatalf("UpdateLatestRelease: %v", err)
	}
	if changed {
		t.Errorf("changed = true, want false for older date")
	}
}

func TestAuthorFileStore_SortsAuthors(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[
        {"Name":"作者B","URL":"u","LatestReleaseDate":"2025-01-01T00:00:00Z","LatestReleaseTitle":"B作","LatestReleaseURL":"b"},
        {"Name":"作者A","URL":"u","LatestReleaseDate":"2026-12-31T00:00:00Z","LatestReleaseTitle":"A作","LatestReleaseURL":"a"}
    ]`)
	s := NewAuthorFileStore(store, "authors")

	_, err := s.UpdateLatestRelease(context.Background(), "作者A", futureRelease, "A作", "a")
	if err != nil {
		t.Fatalf("UpdateLatestRelease: %v", err)
	}
	obj, _ := store.Get(context.Background(), "authors")
	authors, err := DecodeAuthors(obj.Body)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, author := range authors {
		names = append(names, author.Author.Name)
	}
	if !slices.Equal(names, []string{"作者A", "作者B"}) {
		t.Errorf("authors=%v", names)
	}
}

func TestAuthorUpdateKeepsBothNamelessRecords(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[{"Name":"","Memo":"first"},{"Name":"","Memo":"second"},{"Name":"作者"}]`)
	if _, err := NewAuthorFileStore(store, "authors").UpdateLatestRelease(t.Context(), "作者", futureRelease, "新作", "u"); err != nil {
		t.Fatal(err)
	}
	obj, _ := store.Get(t.Context(), "authors")
	authors, err := DecodeAuthors(obj.Body)
	if err != nil || len(authors) != 3 || authors[1].Author.Name != "" || authors[2].Author.Name != "" ||
		string(authors[1].Extra["Memo"]) != `"first"` || string(authors[2].Extra["Memo"]) != `"second"` {
		t.Fatalf("authors=%s error=%v", obj.Body, err)
	}
}

func TestUnrelatedAuthorUpdatePreservesDuplicateManualFields(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		additional          string
		want                []string
	}{
		{"compatible rows survive", `{"Name":"A","URL":"u"}`, `{"Name":"A","URL":"u","Memo":"manual"}`, "", []string{"", `"manual"`}},
		{"conflicting memos survive", `{"Name":"A","URL":"u","Memo":"first"}`, `{"Name":"A","URL":"u","Memo":"second"}`, "", []string{`"first"`, `"second"`}},
		{"conflicting URLs survive", `{"Name":"A","URL":"u","Memo":"first"}`, `{"Name":"A","URL":"another","Memo":"second"}`, "", []string{`"first"`, `"second"`}},
		{"compatible later rows survive", `{"Name":"A","URL":"u","Memo":"first"}`, `{"Name":"A","URL":"u","Memo":"second"}`, `,{"Name":"A","URL":"u","Memo":"second","Note":"manual"}`, []string{`"first"`, `"second"`, `"second"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemStore()
			store.Seed("authors", "["+tc.first+","+tc.second+tc.additional+`,{"Name":"B"}]`)
			if _, err := NewAuthorFileStore(store, "authors").UpdateLatestRelease(t.Context(), "B", futureRelease, "new", "link"); err != nil {
				t.Fatal(err)
			}
			object, _ := store.Get(t.Context(), "authors")
			rows, err := DecodeAuthors(object.Body)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, row := range rows {
				if row.Author.Name == "A" {
					got = append(got, string(row.Extra["Memo"]))
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("memos=%v want=%v", got, tc.want)
			}
			if tc.additional != "" && string(rows[len(rows)-1].Extra["Note"]) != `"manual"` {
				t.Fatalf("author rows=%s", object.Body)
			}
		})
	}
}

func TestRetentionKeepsManualRecordWithoutReleaseDate(t *testing.T) {
	store := NewMemStore()
	store.Seed("notified", `[{"ASIN":"B0PENDING1","ReleaseDate":"発売未定","Memo":"manual"},{"ASIN":"B0EXPIRED1","ReleaseDate":"2026-08-09T00:00:00Z"}]`)
	s := NewBookFileStore(store, "notified")
	exists, err := s.ApplyRetentionAndExists(t.Context(), "B0EXPIRED1", testNow)
	if err != nil || !exists {
		t.Fatalf("exists=%v error=%v", exists, err)
	}
	obj, _ := store.Get(t.Context(), "notified")
	records, err := DecodeBooks(obj.Body)
	if err != nil || len(records) != 1 || records[0].Book.ASIN != "B0PENDING1" ||
		string(records[0].Extra["Memo"]) != `"manual"` || string(records[0].Extra["ReleaseDate"]) != `"発売未定"` {
		t.Fatalf("notified=%s error=%v", obj.Body, err)
	}
}

func TestDeleteIfUnchangedChecksEveryDuplicate(t *testing.T) {
	store := NewMemStore()
	const same = `{"ASIN":"B0GT2KKGD7","Memo":"original"}`
	const edited = `{"ASIN":"B0GT2KKGD7","Memo":"edited"}`
	const original = "[" + same + "," + edited + "]"
	store.Seed("paper", original)
	s := NewBookFileStore(store, "paper")
	checked, exists, err := s.Record(t.Context(), "B0GT2KKGD7")
	if err != nil || !exists {
		t.Fatalf("exists=%v error=%v", exists, err)
	}
	if err := s.DeleteIfUnchanged(t.Context(), checked); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("delete error=%v", err)
	}
	obj, _ := store.Get(t.Context(), "paper")
	if string(obj.Body) != original {
		t.Fatalf("paper=%s", obj.Body)
	}
	store.Seed("paper", "["+same+","+same+"]")
	if err := s.DeleteIfUnchanged(t.Context(), checked); err != nil {
		t.Fatal(err)
	}
	obj, _ = store.Get(t.Context(), "paper")
	if string(obj.Body) != "[]" {
		t.Fatalf("paper=%s", obj.Body)
	}
}

func TestKnownStateQuerier(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "notified", book.KindleBook{ASIN: "B0KINDLE01"})
	seedBook(store, "upcoming", book.KindleBook{ASIN: "B0KINDLE01"})
	seedBook(store, "paper", book.KindleBook{ASIN: "B0PAPER001"})
	store.Seed("unprocessed", `[]`)

	q := NewKnownStateQuerier(store, "notified", NewBookFileStore(store, "upcoming"), "unprocessed", "paper")
	state, err := q.KnownState(context.Background(), "B0KINDLE01", "B0PAPER001")
	if err != nil {
		t.Fatalf("KnownState: %v", err)
	}
	if !state.NotifiedExists {
		t.Errorf("NotifiedExists = false, want true")
	}
	if state.Upcoming == nil || state.Upcoming.ASIN != "B0KINDLE01" {
		t.Errorf("unexpected Upcoming record: %+v", state.Upcoming)
	}
	if state.Unprocessed != nil {
		t.Errorf("unexpected Unprocessed record: %+v", state.Unprocessed)
	}
	if !state.PaperBookExists {
		t.Errorf("PaperBookExists = false, want true")
	}
}

func TestKnownStateQuerier_MissingObjectErrors(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "notified", book.KindleBook{ASIN: "B0KINDLE01"})
	seedBook(store, "upcoming", book.KindleBook{ASIN: "B0KINDLE01"})
	seedBook(store, "paper", book.KindleBook{ASIN: "B0PAPER001"})
	q := NewKnownStateQuerier(store, "notified", NewBookFileStore(store, "upcoming"), "unprocessed", "paper")
	if _, err := q.KnownState(context.Background(), "B0KINDLE01", "B0PAPER001"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("err = %v, want wrap of ErrObjectNotFound (object 欠落は error)", err)
	}
}

func TestBookFileStore_Delete_AbsentASINIsIdempotent(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "paper", book.KindleBook{ASIN: "B0OTHER0001", Title: "keep"})
	s := NewBookFileStore(store, "paper")

	if err := s.Delete(context.Background(), "B0PAPER001"); err != nil {
		t.Fatalf("Delete on absent ASIN should not error: %v", err)
	}
	obj, _ := store.Get(context.Background(), "paper")
	records, _ := DecodeBooks(obj.Body)
	if len(records) != 1 || records[0].Book.ASIN != "B0OTHER0001" {
		t.Errorf("other record must be kept: %+v", records)
	}
}

func TestBookFileStore_Delete_MissingObjectErrors(t *testing.T) {
	store := NewMemStore()
	s := NewBookFileStore(store, "paper")

	if err := s.Delete(context.Background(), "B0PAPER001"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("err = %v, want wrap of ErrObjectNotFound", err)
	}
	if _, err := store.Get(context.Background(), "paper"); !errors.Is(err, ErrObjectNotFound) {
		t.Errorf("object must not be created on missing: %v", err)
	}
}

func TestBookFileStore_UpdateOneBook_SavesSortOrder(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k",
		book.KindleBook{ASIN: "B0OLD", Title: "old", ReleaseDate: pastRelease},
		book.KindleBook{ASIN: "B0NEW", Title: "new", ReleaseDate: futureRelease},
	)
	s := NewBookFileStore(store, "k")

	if _, err := s.UpdateOneBook(context.Background(), "B0OLD", func(b book.KindleBook) book.KindleBook {
		b.Title = "old!"
		return b
	}); err != nil {
		t.Fatalf("UpdateOneBook: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	records, _ := DecodeBooks(obj.Body)
	want := []string{"B0NEW", "B0OLD"}
	if !asinsEqual(asinOrder(records), want) {
		t.Errorf("order = %v, want %v\n%s", asinOrder(records), want, obj.Body)
	}
}

func TestBookFileStore_ApplyRetention_SavesSortOrder(t *testing.T) {
	store := NewMemStore()
	store.Seed("notified", `[
        {"ASIN":"B0FUTA","Title":"A","ReleaseDate":"2026-12-31T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2026-01-01T00:00:00Z"},
        {"ASIN":"B0FUTB","Title":"B","ReleaseDate":"2027-06-01T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2026-01-01T00:00:00Z"},
        {"ASIN":"B0PAST","Title":"P","ReleaseDate":"2020-01-01T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2020-01-01T00:00:00Z"}
    ]`)
	s := NewBookFileStore(store, "notified")

	if _, err := s.ApplyRetentionAndExists(context.Background(), "B0FUTA", testNow); err != nil {
		t.Fatalf("ApplyRetentionAndExists: %v", err)
	}
	obj, _ := store.Get(context.Background(), "notified")
	records, _ := DecodeBooks(obj.Body)
	want := []string{"B0FUTB", "B0FUTA"}
	if !asinsEqual(asinOrder(records), want) {
		t.Errorf("order = %v, want %v\n%s", asinOrder(records), want, obj.Body)
	}
}

func TestBookFileStore_Delete_SavesSortOrder(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k",
		book.KindleBook{ASIN: "B0OLD", Title: "old", ReleaseDate: pastRelease},
		book.KindleBook{ASIN: "B0MID", Title: "mid", ReleaseDate: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)},
		book.KindleBook{ASIN: "B0NEW", Title: "new", ReleaseDate: futureRelease},
	)
	s := NewBookFileStore(store, "k")

	if err := s.Delete(context.Background(), "B0MID"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	obj, _ := store.Get(context.Background(), "k")
	records, _ := DecodeBooks(obj.Body)
	want := []string{"B0NEW", "B0OLD"}
	if !asinsEqual(asinOrder(records), want) {
		t.Errorf("order = %v, want %v\n%s", asinOrder(records), want, obj.Body)
	}
}

func TestBookFileStore_Books_ReturnsAllInStoredOrder(t *testing.T) {
	store := NewMemStore()
	seedBook(store, "k",
		book.KindleBook{ASIN: "B0FUTURE001", Title: "未来", ReleaseDate: futureRelease, CurrentPrice: book.NewPrice(700)},
		book.KindleBook{ASIN: "B0PAST00001", Title: "過去", ReleaseDate: pastRelease, CurrentPrice: book.NewPrice(500)},
	)
	s := NewBookFileStore(store, "k")

	books, err := s.Books(context.Background())
	if err != nil {
		t.Fatalf("Books: %v", err)
	}
	got := []string{books[0].ASIN, books[1].ASIN}
	if !asinsEqual(got, []string{"B0FUTURE001", "B0PAST00001"}) {
		t.Errorf("order = %v, want [B0FUTURE001 B0PAST00001]", got)
	}
	if !books[0].CurrentPrice.Valid() || books[0].CurrentPrice.Yen() != 700 {
		t.Errorf("price not preserved: %+v", books[0].CurrentPrice)
	}
}

func TestBookFileStore_Books_MissingObjectErrors(t *testing.T) {
	s := NewBookFileStore(NewMemStore(), "k")
	books, err := s.Books(context.Background())
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("err = %v, want wrap of ErrObjectNotFound", err)
	}
	if books != nil {
		t.Errorf("want nil books on missing object, got %+v", books)
	}
}

func TestAuthorFileStore_Authors_ReturnsAllInStoredOrder(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[{"Name":"作者A","URL":"u","LatestReleaseDate":"2026-12-31T00:00:00Z","LatestReleaseTitle":"A作","LatestReleaseURL":"a"},{"Name":"作者B","URL":"u","LatestReleaseDate":"2025-01-01T00:00:00Z","LatestReleaseTitle":"B作","LatestReleaseURL":"b"}]`)
	s := NewAuthorFileStore(store, "authors")

	authors, err := s.Authors(context.Background())
	if err != nil {
		t.Fatalf("Authors: %v", err)
	}
	if len(authors) != 2 {
		t.Fatalf("len = %d, want 2", len(authors))
	}
	if authors[0].Name != "作者A" || authors[1].Name != "作者B" {
		t.Errorf("order = %v, want [作者A 作者B]", []string{authors[0].Name, authors[1].Name})
	}
}

func TestAuthorFileStore_Authors_MissingObjectErrors(t *testing.T) {
	s := NewAuthorFileStore(NewMemStore(), "authors")
	authors, err := s.Authors(context.Background())
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("err = %v, want wrap of ErrObjectNotFound", err)
	}
	if authors != nil {
		t.Errorf("want nil authors on missing object, got %+v", authors)
	}
}

func findAuthorLatestRelease(t *testing.T, s *AuthorFileStore, name string) time.Time {
	t.Helper()
	authors, err := s.Authors(context.Background())
	if err != nil {
		t.Fatalf("Authors: %v", err)
	}
	for _, a := range authors {
		if a.Name == name {
			return a.LatestReleaseDate
		}
	}
	t.Fatalf("author %q not found", name)
	return time.Time{}
}

func TestAuthorFileStore_UpdateLatestRelease_KeepsMaxDateRegardlessOfOrder(t *testing.T) {
	const seedJSON = `[{"Name":"海李","URL":"u","LatestReleaseDate":"2025-01-01T00:00:00Z","LatestReleaseTitle":"旧作","LatestReleaseURL":"old"}]`
	older := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	orders := []struct {
		name  string
		dates []time.Time
	}{
		{name: "古い順(older→newer)で呼んでもnewerが残る", dates: []time.Time{older, newer}},
		{name: "新しい順(newer→older)で呼んでもnewerが残る", dates: []time.Time{newer, older}},
	}
	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemStore()
			store.Seed("authors", seedJSON)
			s := NewAuthorFileStore(store, "authors")

			for _, d := range tc.dates {
				if _, err := s.UpdateLatestRelease(context.Background(), "海李", d, "作", "u"); err != nil {
					t.Fatalf("UpdateLatestRelease(%v): %v", d, err)
				}
			}
			got := findAuthorLatestRelease(t, s, "海李")
			if !got.Equal(newer) {
				t.Errorf("LatestReleaseDate = %v, want %v (処理順に依存せず最大日付)", got, newer)
			}
		})
	}
}

func TestAuthorFileStore_UpdateLatestRelease_AbsentAuthorNoReadd(t *testing.T) {
	store := NewMemStore()
	store.Seed("authors", `[{"Name":"別人","URL":"u","LatestReleaseDate":"2025-01-01T00:00:00Z","LatestReleaseTitle":"x","LatestReleaseURL":"y"}]`)
	s := NewAuthorFileStore(store, "authors")

	changed, err := s.UpdateLatestRelease(context.Background(), "不在作者", futureRelease, "新作", "u")
	if err != nil {
		t.Fatalf("UpdateLatestRelease: %v", err)
	}
	if changed {
		t.Errorf("changed = true, want false for absent author")
	}
	authors, _ := s.Authors(context.Background())
	if len(authors) != 1 {
		t.Errorf("absent author must not be re-added: got %+v", authors)
	}
	for _, a := range authors {
		if a.Name == "不在作者" {
			t.Errorf("absent author was re-added: %+v", authors)
		}
	}
}

func TestBookFileStore_ApplyRetentionAndExists_Boundary(t *testing.T) {
	store := NewMemStore()
	store.Seed("notified", `[
        {"ASIN":"B0EQULA0001","Title":"同時刻","ReleaseDate":"2026-08-09T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2026-01-01T00:00:00Z"},
        {"ASIN":"B0NEXT00001","Title":"翌日","ReleaseDate":"2026-08-10T00:00:00Z","CurrentPrice":0,"MaxPrice":0,"URL":"","CreatedAt":"2026-01-01T00:00:00Z"}
    ]`)
	s := NewBookFileStore(store, "notified")

	if _, err := s.ApplyRetentionAndExists(context.Background(), "B0EQULA0001", testNow); err != nil {
		t.Fatalf("ApplyRetentionAndExists: %v", err)
	}
	obj, _ := store.Get(context.Background(), "notified")
	body := string(obj.Body)
	if strings.Contains(body, "B0EQULA0001") {
		t.Errorf("発売日==now は保存期間適用で除外される: %s", body)
	}
	if !strings.Contains(body, "B0NEXT00001") {
		t.Errorf("発売日が now より1日後は保持される: %s", body)
	}
}

func TestAuthorRestoreProtectsManualPredecessorInEitherOrder(t *testing.T) {
	for _, order := range []string{"XY", "YX", "X"} {
		t.Run(order, func(t *testing.T) {
			store := NewMemStore()
			authors := NewAuthorFileStore(store, "authors")
			var writes []AuthorReleaseWrite
			rows := map[rune]AuthorRecord{}
			var previous AuthorRecord
			for _, title := range "OXY" {
				row := AuthorRecord{Author: book.Author{Name: "A", LatestReleaseTitle: string(title)}}
				rows[title] = row
				if title != 'O' {
					before, err := authorRecordDigest(previous)
					if err != nil {
						t.Fatal(err)
					}
					after, err := authorRecordDigest(row)
					if err != nil {
						t.Fatal(err)
					}
					writes = append(writes, AuthorReleaseWrite{Before: before, After: after, OriginalRows: []authorReleaseOrigin{{Owned: true, Record: previous}}})
				}
				previous = row
			}
			var current []AuthorRecord
			for _, title := range order {
				current = append(current, rows[title])
			}
			body, err := EncodeAuthors(current)
			if err != nil {
				t.Fatal(err)
			}
			store.Seed("authors", string(body))
			if err := authors.RestoreLatestRelease(t.Context(), "A", writes); err != nil {
				t.Fatal(err)
			}
			got, err := store.Get(t.Context(), "authors")
			if err != nil || strings.Count(string(got.Body), `"O"`) != 1 || strings.Count(string(got.Body), `"X"`) != len(order)-1 {
				t.Fatal(err, string(got.Body))
			}
		})
	}
}

func TestAuthorUpdateReconcilesRestoreBeforeCountingRows(t *testing.T) {
	for _, when := range []string{"first read", "after conflict"} {
		t.Run(when, func(t *testing.T) {
			store := NewMemStore()
			authors := NewAuthorFileStore(store, "authors")
			rows, err := DecodeAuthors([]byte(`[{"Name":"A","LatestReleaseTitle":"O","LatestReleaseDate":"2026-12-01","Memo":"original"},{"Name":"A","LatestReleaseTitle":"X","LatestReleaseDate":"2026-12-25","Memo":"original"},{"Name":"A","LatestReleaseTitle":"Other","LatestReleaseDate":"2026-12-02","Memo":"second"}]`))
			if err != nil {
				t.Fatal(err)
			}
			digest := func(row AuthorRecord) string {
				id, err := authorRecordDigest(row)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			old, x, second := rows[0], rows[1], rows[2]
			encode := func(first AuthorRecord) []byte {
				b, err := EncodeAuthors([]AuthorRecord{first, second})
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			store.Seed("authors", string(encode(x)))
			restore := func() {
				obj, err := store.Get(t.Context(), "authors")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Put(t.Context(), "authors", encode(old), PutOptions{IfMatch: obj.ETag, RestoreID: "receipt"}); err != nil {
					t.Fatal(err)
				}
			}
			if when == "first read" {
				restore()
			}
			baseline := map[string]int{digest(x): 1, digest(second): 1}
			confirmed := false
			_, _, err = authors.ApplyAuthorRelease(t.Context(), "A", AuthorRelease{Title: "Z", Date: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)}, AuthorReleaseUpdate{
				BaselineRows: baseline, Rejected: []AuthorReleaseWrite{{Before: digest(old), After: digest(x), OriginalRows: []authorReleaseOrigin{{Record: old, Owned: true}}}},
				Reconcile: func(snapshot AuthorRestoreSnapshot) (map[string]string, AuthorReleaseAliases, error) {
					if snapshot.RestoreID == "receipt" {
						confirmed = true
						return map[string]string{digest(x): ""}, nil, nil
					}
					return nil, nil, nil
				},
				RecordWrites: func([]AuthorReleaseWrite) (func(error) error, error) {
					if !confirmed {
						restore()
					}
					return nil, nil
				},
			})
			if err != nil || !confirmed || baseline[digest(x)] != 1 || len(baseline) != 2 {
				t.Fatal(err, confirmed, baseline)
			}
			got, err := authors.Authors(t.Context())
			if err != nil || len(got) != 2 || got[0].LatestReleaseTitle != "Z" || got[1].LatestReleaseTitle != "Z" {
				t.Fatal(err, got)
			}
		})
	}
}
