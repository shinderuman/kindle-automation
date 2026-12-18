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
	Seen         map[string]bool
	Pending      map[string]candidateWork
	PaperMatches map[string]paperMatch
}

type paperMatch struct {
	Source      storage.BookRecord
	KindleASIN  string
	ReleaseDate time.Time
}

type candidateWork struct {
	Notify  bool
	Kind    Kind
	Authors []string
	Paper   *storage.BookRecord
}

func NewCandidateJournal(path string) *CandidateJournal {
	return &CandidateJournal{path: path, state: newCandidateState()}
}

func newCandidateState() candidateState {
	return candidateState{
		Seen: make(map[string]bool), Pending: make(map[string]candidateWork), PaperMatches: make(map[string]paperMatch),
	}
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
	data, err := os.ReadFile(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	state := newCandidateState()
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("read candidate journal: %w", err)
	}
	j.state = state
	return nil
}

func (j *CandidateJournal) update(change func(*candidateState)) error {
	state := candidateState{
		Seen:         maps.Clone(j.state.Seen),
		Pending:      maps.Clone(j.state.Pending),
		PaperMatches: maps.Clone(j.state.PaperMatches),
	}
	change(&state)
	if j.path != "" {
		file, err := os.CreateTemp(filepath.Dir(j.path), ".candidates-*")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		if err := errors.Join(json.NewEncoder(file).Encode(state), file.Close()); err != nil {
			return err
		}
		if err := os.Rename(file.Name(), j.path); err != nil {
			return err
		}
	}
	j.state = state
	return nil
}
