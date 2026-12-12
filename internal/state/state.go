package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type FileState struct {
	LocalSHA256        string    `json:"local_sha256,omitempty"`
	RemoteETag         string    `json:"remote_etag,omitempty"`
	RemoteFingerprint  string    `json:"remote_fingerprint,omitempty"`
	RemoteModTime      string    `json:"remote_mod_time,omitempty"`
	RemoteSize         int64     `json:"remote_size,omitempty"`
	LastSync           time.Time `json:"last_sync,omitempty"`
	ConflictFile       string    `json:"conflict_file,omitempty"`
	ConflictRemoteETag string    `json:"conflict_remote_etag,omitempty"`
	ConflictRemoteFP   string    `json:"conflict_remote_fp,omitempty"`
}

type persisted struct {
	Version int                  `json:"version"`
	Files   map[string]FileState `json:"files"`
}

type Store struct {
	mu    sync.RWMutex
	path  string
	files map[string]FileState
}

func Load(path string) (*Store, error) {
	s := &Store{
		path:  path,
		files: make(map[string]FileState),
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}

	var p persisted
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", path, err)
	}
	if p.Files != nil {
		s.files = p.Files
	}
	return s, nil
}

func (s *Store) Get(key string) (FileState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fs, ok := s.files[key]
	return fs, ok
}

func (s *Store) Set(key string, fs FileState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[key] = fs
	return s.saveLocked()
}

func (s *Store) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, key)
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	data, err := json.MarshalIndent(persisted{
		Version: 1,
		Files:   s.files,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp state: %w", err)
	}
	return nil
}
