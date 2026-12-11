package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shinderuman/kindle-automation/internal/amazon"
	"github.com/shinderuman/kindle-automation/internal/config"
	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/gist"
	"github.com/shinderuman/kindle-automation/internal/storage"
)

type Kind string

const (
	Sale          Kind = "sale"
	NewRelease    Kind = "new-release"
	PaperToKindle Kind = "paper-to-kindle"
)

type Keys struct {
	CheckerConfig string
	Excluded      string
	Unprocessed   string
	Authors       string
	Paper         string
	Notified      string
	Upcoming      string
}

func ObjectKeys() Keys {
	return Keys{
		CheckerConfig: "checker_configs.json",
		Excluded:      "excluded_title_keywords.json",
		Unprocessed:   "unprocessed_asins.json",
		Authors:       "authors.json",
		Paper:         "paper_books_asins.json",
		Notified:      "notified_asins.json",
		Upcoming:      "upcoming_asins.json",
	}
}

type Catalog interface {
	Product(context.Context, string) (amazon.Product, error)
	Search(context.Context, string, string) ([]amazon.SearchHit, error)
}

type Notifier interface {
	Notify(context.Context, string) error
}

type Runner struct {
	catalog  Catalog
	config   config.CheckerConfigs
	keywords []string
	tracked  *storage.BookFileStore
	authors  *storage.AuthorFileStore
	paper    *storage.BookFileStore
	notified *storage.BookFileStore
	upcoming *storage.BookFileStore
	known    *storage.KnownStateQuerier
	journal  *CandidateJournal
	notify   Notifier
	gist     gist.GistUpdater
	tag      string
	logger   *slog.Logger
	now      func() time.Time
}

func LoadConfig(ctx context.Context, store storage.ObjectStore, key string, kind Kind, gistOnly bool) (config.CheckerConfigs, error) {
	var section string
	switch kind {
	case Sale:
		section = "SaleChecker"
	case NewRelease:
		section = "NewReleaseChecker"
	case PaperToKindle:
		section = "PaperToKindleChecker"
	default:
		return config.CheckerConfigs{}, fmt.Errorf("unknown check %q", kind)
	}
	obj, err := store.Get(ctx, key)
	if err != nil {
		return config.CheckerConfigs{}, fmt.Errorf("read %s: %w", key, err)
	}
	settings, err := config.DecodeCheckerConfigs(obj.Body, section, gistOnly)
	if err == nil && !gistOnly && Enabled(settings, kind) {
		err = settings.Validate(section)
	}
	return settings, err
}

func LoadKeywords(ctx context.Context, store storage.ObjectStore, key string) ([]string, error) {
	obj, err := store.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	var keywords []string
	if err := json.Unmarshal(obj.Body, &keywords); err != nil {
		return nil, fmt.Errorf("decode %s: %w", key, err)
	}
	if keywords == nil {
		return nil, fmt.Errorf("decode %s: expected a JSON string array", key)
	}
	return keywords, nil
}

func New(store storage.ObjectStore, keys Keys, catalog Catalog, settings config.CheckerConfigs, keywords []string,
	notifier Notifier, updater gist.GistUpdater, partnerTag string, logger *slog.Logger, journal *CandidateJournal) *Runner {
	return &Runner{
		catalog: catalog, config: settings, keywords: keywords, tag: partnerTag, notify: notifier, gist: updater,
		tracked:  storage.NewBookFileStore(store, keys.Unprocessed),
		authors:  storage.NewAuthorFileStore(store, keys.Authors),
		paper:    storage.NewBookFileStore(store, keys.Paper),
		notified: storage.NewBookFileStore(store, keys.Notified),
		upcoming: storage.NewBookFileStore(store, keys.Upcoming),
		known:    storage.NewKnownStateQuerier(store, keys.Notified, keys.Upcoming, keys.Unprocessed, keys.Paper),
		logger:   logger, now: time.Now, journal: journal,
	}
}

func Enabled(settings config.CheckerConfigs, kind Kind) bool {
	switch kind {
	case Sale:
		return settings.SaleChecker.Enabled
	case NewRelease:
		return settings.NewReleaseChecker.Enabled
	case PaperToKindle:
		return settings.PaperToKindleChecker.Enabled
	}
	return false
}

func (r *Runner) Run(ctx context.Context, kind Kind) error {
	var failures []error
	var resumedPaper map[string]bool
	var releaseRun *newReleaseRun
	if kind == NewRelease {
		releaseRun = newReleaseChecks()
	}
	if r.journal != nil {
		unlock, err := r.journal.lock(ctx)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if kind == NewRelease || kind == PaperToKindle {
		if r.journal == nil {
			return fmt.Errorf("candidate journal is required for %s", kind)
		}
		if err := r.journal.load(); err != nil {
			return err
		}
		if err := r.rememberNotified(ctx); err != nil {
			return err
		}
		resumedPaper, failures = r.resumeCandidates(ctx, kind, releaseRun)
		if err := errors.Join(failures...); amazon.AccessRestricted(err) {
			return err
		}
	}
	var list []string
	var check func(context.Context, string) error
	switch kind {
	case Sale:
		targets, err := r.tracked.Books(ctx)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, b := range book.DedupBooks(targets) {
			list = append(list, b.ASIN)
		}
		check = r.checkSale
	case NewRelease:
		authors, err := r.authors.Authors(ctx)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, author := range book.DedupAuthors(authors) {
			list = append(list, author.Name)
		}
		check = func(ctx context.Context, author string) error {
			return r.checkAuthor(ctx, author, list, releaseRun)
		}
	case PaperToKindle:
		targets, err := r.paperQueue(ctx)
		if err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, b := range targets {
			list = append(list, b.ASIN)
		}
		check = r.checkPaperBook
	default:
		return fmt.Errorf("unknown check %q", kind)
	}
	handled := 0
	for _, item := range list {
		if item == "" || resumedPaper[item] {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		handled++
		if err := check(ctx, item); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", item, err))
			if amazon.AccessRestricted(err) {
				break
			}
		}
	}
	if ctx.Err() != nil {
		return errors.Join(append(failures, ctx.Err())...)
	}
	failures = append(failures, r.refreshGist(ctx, kind))
	if kind == NewRelease && r.config.PaperToKindleChecker.GistID != "" &&
		r.config.PaperToKindleChecker.GistFilename != "" {
		failures = append(failures, r.refreshGist(ctx, PaperToKindle))
	}
	r.logger.Info("check_finished", "check", kind, "processed", handled)
	return errors.Join(failures...)
}

func (r *Runner) RefreshGist(ctx context.Context, kind Kind) error {
	if r.journal != nil {
		unlock, err := r.journal.lock(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		if kind == PaperToKindle {
			if err := r.journal.load(); err != nil {
				return err
			}
		}
	}
	return r.refreshGist(ctx, kind)
}

func (r *Runner) refreshGist(ctx context.Context, kind Kind) error {
	var id, filename, markdown string
	if kind == NewRelease {
		authors, err := r.authors.Authors(ctx)
		if err != nil {
			return err
		}
		id, filename = r.config.NewReleaseChecker.GistID, r.config.NewReleaseChecker.GistFilename
		markdown = gist.AuthorsMarkdown(book.SortAuthors(book.DedupAuthors(authors)))
	} else {
		var books []book.KindleBook
		var err error
		switch kind {
		case Sale:
			id, filename = r.config.SaleChecker.GistID, r.config.SaleChecker.GistFilename
			books, err = r.tracked.Books(ctx)
		case PaperToKindle:
			id, filename = r.config.PaperToKindleChecker.GistID, r.config.PaperToKindleChecker.GistFilename
			books, err = r.paperQueue(ctx)
		default:
			return fmt.Errorf("unknown Gist %q", kind)
		}
		if err != nil {
			return err
		}
		markdown = gist.BooksMarkdown(book.SortBooks(book.DedupBooks(books)))
	}
	if id == "" || filename == "" {
		return fmt.Errorf("%s Gist needs GistID and GistFilename", kind)
	}
	if err := r.gist.Update(ctx, id, filename, markdown); err != nil {
		return fmt.Errorf("update %s Gist: %w", kind, err)
	}
	return nil
}
