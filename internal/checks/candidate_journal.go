package checks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shinderuman/kindle-automation/internal/storage"
)

type CandidateJournal struct {
	path                 string
	mu                   sync.Mutex
	state                candidateState
	previousRequest      candidateState
	activeRequestID      string
	unsentRequestID      string
	acknowledgedAuthorID string
	syncDir              func(string) error
	rename               func(string, string) error
	syncRequest          func(*os.File) error
	cancelMarker         func(string, int64) error
}

const requestArmed = "request-armed\n"
const requestAborted = "request-abort\n"
const authorRequestArmed = "author--armed\n"
const authorRequestOwned = "author--owned\n"
const requestIDPrefix = "request-id "

type authorRestoreAttempt struct {
	Results  []string
	Revision string
	Author   string
	Digests  []string
	Aliases  []storage.AuthorReleaseAlias
}

type completedAuthorHistory struct {
	Writes   []storage.AuthorReleaseWrite
	Observed map[string]int `json:",omitempty"`
	Verified bool           `json:",omitempty"`
}

type candidateState struct {
	RestoreAttempts        map[string]authorRestoreAttempt `json:",omitempty"`
	ObservedUpcoming       map[string]bool                 `json:",omitempty"`
	Seen                   map[string]bool
	SeenAuthors            map[string]map[string]storage.SeenAuthorRelease `json:",omitempty"`
	Pending                map[string]candidateWork
	PaperMatches           map[string]paperMatch                              `json:",omitempty"`
	AuthorUpdates          map[string]candidateWork                           `json:",omitempty"`
	RejectedContributors   map[string]map[string][]storage.AuthorReleaseWrite `json:",omitempty"`
	ConsumedAuthorRestores map[string]map[string]string                       `json:",omitempty"`
	AuthorRestoreAliases   map[string][]storage.AuthorReleaseAlias            `json:",omitempty"`
	CompletedAuthorWrites  map[string]map[string]completedAuthorHistory       `json:",omitempty"`
	AuthorAcknowledgement  string                                             `json:",omitempty"`
}

type paperMatch struct {
	Source       storage.BookRecord
	OtherSources []storage.BookRecord `json:",omitempty"`
	KindleASIN   string
	ReleaseDate  time.Time
	Alternatives []paperMatch `json:",omitempty"`
}

type candidateWork struct {
	Kind                Kind
	Kindle              storage.BookRecord
	Author              string
	Coauthors           []string                                `json:",omitempty"`
	AuthorRelease       *candidateAuthorRelease                 `json:",omitempty"`
	AuthorReleaseWrites map[string][]storage.AuthorReleaseWrite `json:",omitempty"`
	AuthorObservations  map[string]map[string]int               `json:",omitempty"`
	AuthorsApplied      bool                                    `json:",omitempty"`
	Paper               *storage.BookRecord                     `json:",omitempty"`
	PaperOtherSources   []storage.BookRecord                    `json:",omitempty"`
	PaperAlternatives   []string                                `json:",omitempty"`
	Notify              bool
	UpcomingSaved       bool
	UpcomingRevision    string `json:",omitempty"`
	PaperDeleteStarted  bool   `json:",omitempty"`
	NotificationReady   bool   `json:",omitempty"`
	NotificationStarted bool   `json:",omitempty"`
}

type candidateAuthorRelease struct {
	Date             time.Time
	Title            string
	URL              string
	FromProduct      bool     `json:",omitempty"`
	Contributors     []string `json:",omitempty"`
	PurchasePriceYen *int     `json:",omitempty"`
}

func NewCandidateJournal(path string) *CandidateJournal {
	journal := &CandidateJournal{path: path, syncDir: syncJournalDirectory, rename: os.Rename, syncRequest: (*os.File).Sync}
	journal.cancelMarker = journal.cancelRequestMarker
	return journal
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
	if err := j.recoverBeforeRequest(); err != nil {
		return err
	}
	state, err := readCandidateState(j.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read candidate journal: %w", err)
	}
	j.state = state
	return nil
}

func (j *CandidateJournal) update(change func(*candidateState)) error {
	if j.path != "" {
		if err := j.recoverBeforeRequest(); err != nil {
			return err
		}
	}
	j.previousRequest = candidateState{}
	return j.updateState(change)
}

func (j *CandidateJournal) confirmRestore(id string) error {
	j.previousRequest = candidateState{}
	var confirmed candidateState
	err := j.updateState(func(state *candidateState) {
		attempt := state.RestoreAttempts[id]
		state.recordAuthorRestores(attempt.Author, attempt.Digests, "")
		if len(attempt.Aliases) > 0 {
			state.AuthorRestoreAliases[attempt.Author] = slices.Concat(state.AuthorRestoreAliases[attempt.Author], attempt.Aliases)
		}
		delete(state.RestoreAttempts, id)
		confirmed = *state
	})
	if err != nil && j.path != "" {
		_, backupErr := j.write(j.path+".before-request", confirmed)
		return errors.Join(err, backupErr)
	}
	return err
}

func (j *CandidateJournal) updateState(change func(*candidateState)) error {
	state := candidateState{
		RestoreAttempts:  maps.Clone(j.state.RestoreAttempts),
		ObservedUpcoming: make(map[string]bool),
		Seen:             make(map[string]bool), Pending: make(map[string]candidateWork), PaperMatches: make(map[string]paperMatch),
		SeenAuthors:            make(map[string]map[string]storage.SeenAuthorRelease),
		AuthorUpdates:          make(map[string]candidateWork),
		RejectedContributors:   make(map[string]map[string][]storage.AuthorReleaseWrite),
		ConsumedAuthorRestores: make(map[string]map[string]string),
		AuthorRestoreAliases:   make(map[string][]storage.AuthorReleaseAlias),
		CompletedAuthorWrites:  make(map[string]map[string]completedAuthorHistory),
	}
	maps.Copy(state.ObservedUpcoming, j.state.ObservedUpcoming)
	maps.Copy(state.Seen, j.state.Seen)
	maps.Copy(state.SeenAuthors, j.state.SeenAuthors)
	maps.Copy(state.Pending, j.state.Pending)
	maps.Copy(state.PaperMatches, j.state.PaperMatches)
	maps.Copy(state.AuthorUpdates, j.state.AuthorUpdates)
	maps.Copy(state.RejectedContributors, j.state.RejectedContributors)
	maps.Copy(state.ConsumedAuthorRestores, j.state.ConsumedAuthorRestores)
	maps.Copy(state.AuthorRestoreAliases, j.state.AuthorRestoreAliases)
	maps.Copy(state.CompletedAuthorWrites, j.state.CompletedAuthorWrites)
	change(&state)
	if j.path != "" {
		replaced, err := j.write(j.path, state)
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

func (j *CandidateJournal) write(path string, state candidateState) (bool, error) {
	staged, err := j.stage(state)
	if err != nil {
		return false, err
	}
	defer os.Remove(staged)
	if err := j.rename(staged, path); err != nil {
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

func readCandidateState(path string) (candidateState, error) {
	var state candidateState
	data, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(data, &state)
	return state, err
}

func (j *CandidateJournal) updateBeforeRequest(ctx context.Context, change func(*candidateState)) error {
	return j.prepareRequest(ctx, change, requestArmed)
}

func (j *CandidateJournal) prepareRequest(ctx context.Context, change func(*candidateState), marker string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if j.path == "" {
		j.previousRequest = j.state
		return j.updateState(change)
	}
	if err := j.recoverBeforeRequest(); err != nil {
		return err
	}
	previous := j.state
	if _, err := j.write(j.path+".before-request", previous); err != nil {
		return fmt.Errorf("prepare journal recovery before request: %w", err)
	}
	requestID := rand.Text()
	if err := j.updateState(func(state *candidateState) {
		change(state)
		if marker == authorRequestArmed {
			state.AuthorAcknowledgement = "pending:" + requestID
		}
	}); err != nil {
		return errors.Join(err, j.abortBeforeRequest())
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, j.abortBeforeRequest())
	}
	if err := j.armBeforeRequest(previous, requestID, marker); err != nil {
		return errors.Join(err, j.abortBeforeRequest())
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, j.abortBeforeRequest())
	}
	return nil
}

func (j *CandidateJournal) abortBeforeRequest() error {
	if j.path == "" {
		j.state = j.previousRequest
		j.previousRequest = candidateState{}
		return nil
	}
	j.unsentRequestID = j.activeRequestID
	return j.recoverBeforeRequest()
}

func (j *CandidateJournal) armBeforeRequest(previous candidateState, requestID, marker string) error {
	if err := j.publishRequestMarker(previous, requestID, marker); err != nil {
		return err
	}
	j.activeRequestID = requestID
	return j.syncDir(filepath.Dir(j.path))
}

func (j *CandidateJournal) publishRequestMarker(previous candidateState, requestID, marker string) error {
	staged, err := j.stage(previous)
	if err != nil {
		return fmt.Errorf("stage journal request marker: %w", err)
	}
	defer os.Remove(staged)
	if err := j.appendRequestMarker(staged, requestIDPrefix+requestID+"\n"+marker); err != nil {
		return fmt.Errorf("arm journal request: %w", err)
	}
	if err := j.rename(staged, j.path+".before-request"); err != nil {
		return fmt.Errorf("publish journal request marker: %w", err)
	}
	return nil
}

func (j *CandidateJournal) appendRequestMarker(path, marker string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("open journal request marker: %w", err)
	}
	defer file.Close()
	if _, err := file.WriteString(marker); err != nil {
		return err
	}
	return j.syncRequest(file)
}

func (j *CandidateJournal) cancelRequestMarker(path string, offset int64) error {
	return j.writeRequestMarker(path, offset, requestAborted)
}

func (j *CandidateJournal) writeRequestMarker(path string, offset int64, marker string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.WriteAt([]byte(marker), offset); err != nil {
		return err
	}
	return j.syncRequest(file)
}

func (j *CandidateJournal) finishAuthorRequest(putErr error, previous candidateState) error {
	if putErr != nil {
		if j.path != "" {
			j.state = previous
		}
		return j.abortBeforeRequest()
	}
	if j.path == "" {
		j.previousRequest = candidateState{}
		return nil
	}
	j.acknowledgedAuthorID = j.activeRequestID
	path := j.path + ".before-request"
	data, err := os.ReadFile(path)
	if err == nil {
		encoded, marker, _ := bytes.Cut(data, []byte("\n"))
		if j.activeRequestID == "" || string(marker) != requestIDPrefix+j.activeRequestID+"\n"+authorRequestArmed {
			err = errors.New("author request marker does not match acknowledged write")
		} else {
			err = j.confirmAuthorRequest(encoded, j.activeRequestID)
		}
	}
	if err != nil {
		return errors.Join(fmt.Errorf("confirm author request: %w", err), j.recoverBeforeRequest())
	}
	return nil
}

func (j *CandidateJournal) confirmAuthorRequest(encoded []byte, requestID string) error {
	var previous candidateState
	if err := json.Unmarshal(encoded, &previous); err != nil {
		return fmt.Errorf("decode author request recovery: %w", err)
	}
	original, openErr := os.OpenFile(j.path+".before-request", os.O_WRONLY, 0)
	if openErr == nil {
		defer original.Close()
	}
	if err := j.publishRequestMarker(previous, requestID, authorRequestOwned); err != nil {
		return err
	}
	if err := j.syncDir(filepath.Dir(j.path)); err != nil {
		if openErr == nil {
			offset := int64(len(encoded) + len(requestIDPrefix) + len(requestID) + 2)
			if _, openErr = original.WriteAt([]byte(authorRequestOwned), offset); openErr == nil {
				openErr = j.syncRequest(original)
			}
		}
		if openErr != nil {
			return errors.Join(err, openErr, j.syncAuthorAcknowledgement(requestID))
		}
		return err
	}
	return nil
}

func (j *CandidateJournal) syncAuthorAcknowledgement(requestID string) error {
	data, err := os.ReadFile(j.path)
	if err != nil {
		return err
	}
	prefix := `"AuthorAcknowledgement":"`
	offset := bytes.LastIndex(data, []byte(prefix+"pending:"+requestID+`"`))
	if offset < 0 {
		return errors.New("author acknowledgement does not match pending request")
	}
	return j.writeRequestMarker(j.path, int64(offset+len(prefix)), "success")
}

func (j *CandidateJournal) recoverBeforeRequest() error {
	path := j.path + ".before-request"
	unsentPath := j.path + ".request-unsent"
	data, err := os.ReadFile(unsentPath)
	if err == nil {
		path = unsentPath
	} else if errors.Is(err, os.ErrNotExist) {
		data, err = os.ReadFile(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		j.activeRequestID, j.unsentRequestID, j.acknowledgedAuthorID = "", "", ""
		return nil
	}
	if err != nil {
		return fmt.Errorf("read journal recovery: %w", err)
	}
	encoded, marker, _ := bytes.Cut(data, []byte("\n"))
	idLine, status, _ := strings.Cut(string(marker), "\n")
	requestID, hasID := strings.CutPrefix(idLine, requestIDPrefix)
	if path != unsentPath && hasID && requestID != "" && requestID == j.acknowledgedAuthorID {
		switch status {
		case authorRequestArmed:
			if err := j.confirmAuthorRequest(encoded, requestID); err != nil {
				state := j.state
				state.AuthorAcknowledgement = requestID
				if replaced, stateErr := j.write(j.path, state); stateErr != nil {
					if markerErr := j.writeRequestMarker(path, int64(len(data)-len(authorRequestArmed)), authorRequestOwned); markerErr != nil {
						return fmt.Errorf("save acknowledged author request: %w", errors.Join(err, stateErr, markerErr))
					}
					if replaced {
						return fmt.Errorf("sync acknowledged author request: %w", errors.Join(err, stateErr))
					}
				}
			}
			status = authorRequestOwned
		case authorRequestOwned:
			if err := j.syncDir(filepath.Dir(j.path)); err != nil {
				return fmt.Errorf("sync confirmed author request: %w", err)
			}
		}
	}
	if path != unsentPath && hasID && requestID != "" && status != authorRequestOwned && strings.HasPrefix(status, "author--") {
		state, err := readCandidateState(j.path)
		if err != nil {
			return fmt.Errorf("read author acknowledgement: %w", err)
		}
		if state.AuthorAcknowledgement == requestID || state.AuthorAcknowledgement == "success:"+requestID {
			status = authorRequestOwned
		}
	}
	armed := path != unsentPath && (string(marker) == requestArmed || hasID && (status == requestArmed || status == authorRequestOwned))
	var preserveErr error
	if armed && status == requestArmed && hasID && j.unsentRequestID != "" && requestID == j.unsentRequestID {
		armed = false
		if err := j.rename(path, unsentPath); err == nil {
			path = unsentPath
			preserveErr = j.syncDir(filepath.Dir(j.path))
		} else {
			preserveErr = errors.Join(err, j.cancelMarker(path, int64(len(data)-len(requestArmed))))
		}
	}
	if !armed {
		var previous candidateState
		if err := json.Unmarshal(encoded, &previous); err != nil {
			return fmt.Errorf("decode journal recovery: %w", err)
		}
		j.state = previous
		if _, err := j.write(j.path, previous); err != nil {
			return errors.Join(preserveErr, fmt.Errorf("restore journal before request: %w", err))
		}
	} else if status == authorRequestOwned {
		state, err := readCandidateState(j.path)
		if err != nil {
			return fmt.Errorf("read confirmed author request state: %w", err)
		}
		j.state = state
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove journal recovery: %w", err)
	}
	j.activeRequestID, j.unsentRequestID, j.acknowledgedAuthorID = "", "", ""
	if armed {
		return nil
	}
	if err := j.syncDir(filepath.Dir(j.path)); err != nil {
		return fmt.Errorf("sync journal recovery removal: %w", err)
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
