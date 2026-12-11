package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/shinderuman/kindle-automation/internal/storage"
)

type CandidateJournal struct {
	path    string
	mu      sync.Mutex
	state   candidateState
	syncDir func(string) error
}

type candidateState struct {
	Seen    map[string]bool
	Pending map[string]candidateWork
}

type candidateWork struct {
	Kind                Kind
	Kindle              storage.BookRecord
	Author              string
	Coauthors           []string                `json:",omitempty"`
	AuthorRelease       *candidateAuthorRelease `json:",omitempty"`
	Paper               *storage.BookRecord     `json:",omitempty"`
	Notify              bool
	UpcomingSaved       bool
	UpcomingRevision    string `json:",omitempty"`
	PaperDeleteStarted  bool   `json:",omitempty"`
	NotificationReady   bool   `json:",omitempty"`
	NotificationStarted bool   `json:",omitempty"`
}

type candidateAuthorRelease struct {
	Date        time.Time
	Title       string
	URL         string
	FromProduct bool `json:",omitempty"`
}

func NewCandidateJournal(path string) *CandidateJournal {
	return &CandidateJournal{path: path, syncDir: syncJournalDirectory}
}

func (j *CandidateJournal) lock(ctx context.Context) (func(), error) {
	if err := waitForLock(ctx, func() error {
		if j.mu.TryLock() {
			return nil
		}
		return syscall.EWOULDBLOCK
	}); err != nil {
		return nil, err
	}
	if j.path == "" {
		return j.mu.Unlock, nil
	}
	if err := os.MkdirAll(filepath.Dir(j.path), 0o700); err != nil {
		j.mu.Unlock()
		return nil, err
	}
	file, err := os.OpenFile(j.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		j.mu.Unlock()
		return nil, err
	}
	unlock := func() {
		file.Close()
		j.mu.Unlock()
	}
	if err := waitForLock(ctx, func() error { return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }); err != nil {
		unlock()
		return nil, fmt.Errorf("lock candidate journal: %w", err)
	}
	return unlock, nil
}

func waitForLock(ctx context.Context, attempt func() error) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := attempt(); !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

func (j *CandidateJournal) load() error {
	if j.path == "" {
		return nil
	}
	var state candidateState
	data, err := os.ReadFile(j.path)
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read candidate journal: %w", err)
	}
	j.state = state
	return nil
}

func (j *CandidateJournal) update(change func(*candidateState)) error {
	state := candidateState{
		Seen: make(map[string]bool), Pending: make(map[string]candidateWork),
	}
	maps.Copy(state.Seen, j.state.Seen)
	maps.Copy(state.Pending, j.state.Pending)
	change(&state)
	if j.path != "" {
		replaced, err := j.write(state)
		if replaced {
			j.state = state
		}
		if err != nil {
			return fmt.Errorf("write candidate journal: %w", err)
		}
	}
	j.state = state
	return nil
}

func (j *CandidateJournal) write(state candidateState) (bool, error) {
	staged, err := j.stage(state)
	if err != nil {
		return false, err
	}
	defer os.Remove(staged)
	if err := os.Rename(staged, j.path); err != nil {
		return false, err
	}
	return true, j.syncDir(filepath.Dir(j.path))
}

func (j *CandidateJournal) stage(state candidateState) (string, error) {
	dir := filepath.Dir(j.path)
	file, err := os.CreateTemp(dir, ".candidates-*")
	if err != nil {
		return "", err
	}
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	if err := errors.Join(encoder.Encode(state), file.Sync(), file.Close()); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func (j *CandidateJournal) markNotificationStarted(pending candidateWork) error {
	asin := pending.Kindle.Book.ASIN
	pending.NotificationStarted = true
	mark := func(state *candidateState) { state.Pending[asin] = pending }
	if j.path == "" {
		return j.update(mark)
	}
	previous := j.state
	rollback, err := j.stage(previous)
	if err != nil {
		return fmt.Errorf("prepare notification journal rollback: %w", err)
	}
	defer os.Remove(rollback)
	if err := j.update(mark); err != nil {
		if !j.state.Pending[asin].NotificationStarted {
			return err
		}
		if restoreErr := os.Rename(rollback, j.path); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore notification journal: %w", restoreErr))
		}
		j.state = previous
		return errors.Join(err, j.syncDir(filepath.Dir(j.path)))
	}
	return nil
}

func syncJournalDirectory(dir string) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
