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
	path  string
	mu    sync.Mutex
	state candidateState
}

type candidateState struct {
	Seen          map[string]bool
	Pending       map[string]candidateWork
	RetainedPaper map[string]bool               `json:",omitempty"`
	PaperChecks   map[string]storage.BookRecord `json:",omitempty"`
}

type candidateWork struct {
	Kind               Kind
	Kindle             storage.BookRecord
	Author             string
	Paper              *storage.BookRecord `json:",omitempty"`
	Notify             bool
	UpcomingSaved      bool
	UpcomingRevision   string `json:",omitempty"`
	PaperDeleteStarted bool
}

func NewCandidateJournal(path string) *CandidateJournal {
	return &CandidateJournal{path: path}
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
		RetainedPaper: make(map[string]bool), PaperChecks: make(map[string]storage.BookRecord),
	}
	maps.Copy(state.Seen, j.state.Seen)
	maps.Copy(state.Pending, j.state.Pending)
	maps.Copy(state.RetainedPaper, j.state.RetainedPaper)
	maps.Copy(state.PaperChecks, j.state.PaperChecks)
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
	dir := filepath.Dir(j.path)
	file, err := os.CreateTemp(dir, ".candidates-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	if err := errors.Join(encoder.Encode(state), file.Sync(), file.Close()); err != nil {
		return false, err
	}
	if err := os.Rename(file.Name(), j.path); err != nil {
		return false, err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return true, err
	}
	return true, errors.Join(parent.Sync(), parent.Close())
}
