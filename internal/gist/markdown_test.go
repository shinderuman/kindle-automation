package gist

import (
	"strings"
	"testing"
	"time"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

func TestBooksMarkdown_FormatAndMonsterSuffix(t *testing.T) {
	books := []book.KindleBook{
		{Title: "通常作品", ReleaseDate: time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC), CurrentPrice: book.NewPrice(759), URL: "https://www.amazon.co.jp/dp/B000000001"},
		{Title: "モンスターコミックス作品", ReleaseDate: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), CurrentPrice: book.NewPrice(500), URL: "https://www.amazon.co.jp/dp/B000000002"},
	}
	got := BooksMarkdown(books, false)
	if !strings.HasPrefix(got, "## 合計 2冊\n") {
		t.Errorf("header mismatch: %q", got)
	}
	if !strings.Contains(got, "* [[2026-08-28]通常作品 (759円)](https://www.amazon.co.jp/dp/B000000001)") {
		t.Errorf("normal line missing: %q", got)
	}
	if !strings.Contains(got, "モンスターコミックス作品 👹 (500円)") {
		t.Errorf("monster suffix missing: %q", got)
	}
}

func TestBooksMarkdownRegistrationDate(t *testing.T) {
	books := []book.KindleBook{
		{Title: "モンスターコミックス", ReleaseDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), CurrentPrice: book.NewPrice(500), URL: "https://example.com/1?tag=example-22&ref=wishlist", CreatedAt: time.Date(2025, 12, 20, 15, 0, 0, 0, time.UTC)},
		{Title: "登録日なし", ReleaseDate: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC), CurrentPrice: book.NewPrice(100), URL: "https://example.com/2"},
	}
	want := "## 合計 2冊\n* [[2026-12-21]モンスターコミックス 👹 (500円)](https://example.com/1?tag=example-22&ref=wishlist \"created_at=2025-12-21\")\n* [[2026-12-19]登録日なし (100円)](https://example.com/2)"
	if got := BooksMarkdown(books, true); got != want {
		t.Fatalf("wishlist markdown=%q, want %q", got, want)
	}
	want = strings.Replace(want, ` "created_at=2025-12-21"`, "", 1)
	if got := BooksMarkdown(books, false); got != want {
		t.Fatalf("paper markdown=%q, want %q", got, want)
	}
}

func TestBooksMarkdown_Empty(t *testing.T) {
	got := BooksMarkdown(nil, false)
	if got != "## 合計 0冊\n" {
		t.Errorf("empty = %q", got)
	}
}

func TestBooksMarkdownDisplaysMissingPrice(t *testing.T) {
	got := BooksMarkdown([]book.KindleBook{{Title: "作品 ] 改訂版", URL: "https://example.org/book"}}, false)
	if !strings.Contains(got, `作品 \] 改訂版 (価格取得不可)](https://example.org/book)`) || strings.Contains(got, "0円") {
		t.Fatalf("markdown=%s", got)
	}
}

func TestAuthorsMarkdown_Table(t *testing.T) {
	authors := []book.Author{
		{Name: "海李", URL: "https://www.amazon.co.jp/dp/B00000000A", LatestReleaseDate: time.Date(2025, 12, 28, 0, 0, 0, 0, time.UTC), LatestReleaseTitle: "最新作", LatestReleaseURL: "https://www.amazon.co.jp/dp/B00000000B"},
	}
	got := AuthorsMarkdown(authors)
	if !strings.HasPrefix(got, "## 合計 1人(最新の単行本発売日降順)\n") {
		t.Errorf("header mismatch: %q", got)
	}
	if !strings.Contains(got, "| 作者 | 最新作 |") || !strings.Contains(got, "|------|--------|") {
		t.Errorf("table header missing: %q", got)
	}
	if !strings.Contains(got, "| [海李](https://www.amazon.co.jp/dp/B00000000A) | [[2025-12-28] 最新作](https://www.amazon.co.jp/dp/B00000000B) |") {
		t.Errorf("author row missing: %q", got)
	}
}

func TestAuthorsMarkdown_Empty(t *testing.T) {
	got := AuthorsMarkdown(nil)
	if !strings.HasPrefix(got, "## 合計 0人(最新の単行本発売日降順)\n") {
		t.Errorf("header mismatch: %q", got)
	}
	if !strings.Contains(got, "| 作者 | 最新作 |") || !strings.Contains(got, "|------|--------|") {
		t.Errorf("table header missing: %q", got)
	}
	if strings.Contains(got, "| [") {
		t.Errorf("empty authors must have no data rows: %q", got)
	}
}

func TestAuthorsMarkdownEscapesTableCells(t *testing.T) {
	got := AuthorsMarkdown([]book.Author{{
		Name: "作者 | 名前", URL: "https://example.org/author|name",
		LatestReleaseTitle: "作品 | 特別版\n続き", LatestReleaseURL: "https://example.org/book",
	}})
	if !strings.Contains(got, `[作者 \| 名前](https://example.org/author%7Cname)`) ||
		!strings.Contains(got, `作品 \| 特別版 続き](https://example.org/book)`) {
		t.Fatalf("markdown=%s", got)
	}
}
