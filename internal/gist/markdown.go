package gist

import (
	"fmt"
	"strings"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

func BooksMarkdown(books []book.KindleBook) string {
	lines := make([]string, 0, len(books))
	for _, b := range books {
		title := b.Title
		if strings.Contains(title, "モンスターコミックス") {
			title += " 👹"
		}
		lines = append(lines, fmt.Sprintf("* [[%s]%s (%.0f円)](%s)", b.ReleaseDate.Format("2006-01-02"), title, b.CurrentPrice.Yen(), b.URL))
	}
	return fmt.Sprintf("## 合計 %d冊\n%s", len(books), strings.Join(lines, "\n"))
}

func AuthorsMarkdown(authors []book.Author) string {
	lines := []string{"| 作者 | 最新作 |", "|------|--------|"}
	for _, a := range authors {
		lines = append(lines, fmt.Sprintf("| [%s](%s) | [[%s] %s](%s) |", a.Name, a.URL, a.LatestReleaseDate.Format("2006-01-02"), a.LatestReleaseTitle, a.LatestReleaseURL))
	}
	return fmt.Sprintf("## 合計 %d人(最新の単行本発売日降順)\n%s", len(authors), strings.Join(lines, "\n"))
}
