package book

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

var ErrInvalidReleaseDate = errors.New("invalid release date")

var (
	japaneseDateRe = regexp.MustCompile(`(\d{4})年(\d{1,2})月(\d{1,2})日`)
	slashDateRe    = regexp.MustCompile(`(\d{4})/(\d{1,2})/(\d{1,2})`)
	isoDateRe      = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
)

func ParseReleaseDate(text string) (time.Time, error) {
	trimmed := strings.TrimSpace(text)
	if m := japaneseDateRe.FindStringSubmatch(trimmed); m != nil {
		return buildUTCDate(m[1], m[2], m[3])
	}
	if m := slashDateRe.FindStringSubmatch(trimmed); m != nil {
		return buildUTCDate(m[1], m[2], m[3])
	}
	if m := isoDateRe.FindStringSubmatch(trimmed); m != nil {
		return buildUTCDate(m[1], m[2], m[3])
	}
	return time.Time{}, ErrInvalidReleaseDate
}

func buildUTCDate(yearStr, monthStr, dayStr string) (time.Time, error) {
	date, err := time.Parse("2006/1/2", yearStr+"/"+monthStr+"/"+dayStr)
	if err != nil {
		return time.Time{}, ErrInvalidReleaseDate
	}
	return date, nil
}

func sameDay(a, b time.Time) bool {
	au := a.UTC()
	bu := b.UTC()
	return au.Year() == bu.Year() && au.Month() == bu.Month() && au.Day() == bu.Day()
}
