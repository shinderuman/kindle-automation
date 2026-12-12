package gist

import (
	"fmt"
	"strings"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
)

var (
	linkLabel       = strings.NewReplacer(`\`, `\\`, "|", `\|`, "[", `\[`, "]", `\]`, "\r\n", " ", "\n", " ", "\r", " ")
	linkDestination = strings.NewReplacer("|", "%7C", "(", "%28", ")", "%29", "\\", "%5C", "\n", "%0A", "\r", "%0D")
)

func BooksMarkdown(books []book.KindleBook) string {
	lines := make([]string, 0, len(books))
	for _, b := range books {
		title := b.Title
		if strings.Contains(title, "モンスターコミックス") {
			title += " 👹"
		}
		price := "価格取得不可"
		if b.CurrentPrice.Valid() {
			price = fmt.Sprintf("%.0f円", b.CurrentPrice.Yen())
		}
		lines = append(lines, fmt.Sprintf("* [[%s]%s (%s)](%s)", b.ReleaseDate.Format("2006-01-02"), linkLabel.Replace(title), price, linkDestination.Replace(b.URL)))
	}
	return fmt.Sprintf("## 合計 %d冊\n%s", len(books), strings.Join(lines, "\n"))
}

func AuthorsMarkdown(authors []book.Author) string {
	lines := []string{"| 作者 | 最新作 |", "|------|--------|"}
	for _, a := range authors {
		lines = append(lines, fmt.Sprintf("| [%s](%s) | [[%s] %s](%s) |", linkLabel.Replace(a.Name), linkDestination.Replace(a.URL), a.LatestReleaseDate.Format("2006-01-02"), linkLabel.Replace(a.LatestReleaseTitle), linkDestination.Replace(a.LatestReleaseURL)))
	}
	return fmt.Sprintf("## 合計 %d人(最新の単行本発売日降順)\n%s", len(authors), strings.Join(lines, "\n"))
}
