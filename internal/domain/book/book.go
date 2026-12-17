package book

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

var amazonBookPath = regexp.MustCompile(`/(?:dp|gp/aw/d|gp/product|kindle-dbs/product)/([A-Z0-9]{10})(?:/|$)`)

type Price struct {
	yen   float64
	valid bool
}

func NewPrice(yen float64) Price {
	if yen <= 0 {
		return Price{}
	}
	return Price{yen: yen, valid: true}
}

func UnknownPrice() Price { return Price{} }

func (p Price) Yen() float64 { return p.yen }

func (p Price) Valid() bool { return p.valid }

type KindleBook struct {
	ASIN         string
	Title        string
	ReleaseDate  time.Time
	CurrentPrice Price
	MaxPrice     Price
	URL          string
	CreatedAt    time.Time
}

type Author struct {
	Name               string
	URL                string
	LatestReleaseDate  time.Time
	LatestReleaseTitle string
	LatestReleaseURL   string
}

func maxPrice(candidates ...Price) Price {
	var best Price
	for _, c := range candidates {
		if !c.Valid() {
			continue
		}
		if !best.Valid() || c.Yen() > best.Yen() {
			best = c
		}
	}
	return best
}

func UpdatePriceHistory(old KindleBook, current Price, now time.Time) KindleBook {
	updated := old
	updated.CurrentPrice = current
	updated.MaxPrice = maxPrice(old.MaxPrice, old.CurrentPrice, current)
	if old.CreatedAt.IsZero() {
		updated.CreatedAt = now
	}
	return updated
}

func DedupBooks(books []KindleBook) []KindleBook {
	seen := make(map[string]struct{})
	out := make([]KindleBook, 0, len(books))
	for _, b := range books {
		if b.ASIN == "" {
			out = append(out, b)
			continue
		}
		if _, exists := seen[b.ASIN]; exists {
			continue
		}
		seen[b.ASIN] = struct{}{}
		out = append(out, b)
	}
	return out
}

func SortBooks(books []KindleBook) []KindleBook {
	sorted := append([]KindleBook(nil), books...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sameDay(sorted[i].ReleaseDate, sorted[j].ReleaseDate) {
			return sorted[i].ReleaseDate.After(sorted[j].ReleaseDate)
		}
		return sorted[i].Title < sorted[j].Title
	})
	return sorted
}

func DedupAuthors(authors []Author) []Author {
	seen := make(map[string]struct{})
	out := make([]Author, 0, len(authors))
	for _, a := range authors {
		if a.Name == "" {
			out = append(out, a)
			continue
		}
		if _, exists := seen[a.Name]; exists {
			continue
		}
		seen[a.Name] = struct{}{}
		out = append(out, a)
	}
	return out
}

func SortAuthors(authors []Author) []Author {
	sorted := append([]Author(nil), authors...)
	sort.SliceStable(sorted, func(i, j int) bool { return AuthorBefore(sorted[i], sorted[j]) })
	return sorted
}

func AuthorBefore(a, b Author) bool {
	if !sameDay(a.LatestReleaseDate, b.LatestReleaseDate) {
		return a.LatestReleaseDate.After(b.LatestReleaseDate)
	}
	return a.Name < b.Name
}

func CleanURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func AmazonBookASIN(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.IsAbs() && parsed.Scheme != "https" && parsed.Scheme != "http") {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Host != "" && host != "amazon.co.jp" && !strings.HasSuffix(host, ".amazon.co.jp") {
		return ""
	}
	if match := amazonBookPath.FindStringSubmatch(parsed.Path); match != nil {
		return match[1]
	}
	return ""
}
