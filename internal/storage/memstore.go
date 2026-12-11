package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
)

type MemStore struct {
	mu       sync.Mutex
	objects  map[string]string
	versions map[string]uint64
}

func NewMemStore() *MemStore {
	return &MemStore{objects: make(map[string]string), versions: make(map[string]uint64)}
}

func (s *MemStore) Get(_ context.Context, key string) (Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, ok := s.objects[key]
	if !ok {
		return Object{}, ErrObjectNotFound
	}
	return Object{Body: []byte(body), ETag: memETag(body), VersionID: strconv.FormatUint(s.versions[key], 10)}, nil
}

func (s *MemStore) Put(_ context.Context, key string, body []byte, opts PutOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, exists := s.objects[key]
	if opts.IfNoneMatch == "*" && exists {
		return ErrPreconditionFailed
	}
	if opts.IfMatch != "" {
		if !exists || memETag(existing) != opts.IfMatch {
			return ErrPreconditionFailed
		}
	}
	s.objects[key] = string(body)
	s.versions[key]++
	return nil
}

func (s *MemStore) Seed(key string, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = body
	s.versions[key]++
}

func memETag(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}
