package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrConflict means the file changed since the caller read it.
var ErrConflict = errors.New("config changed since it was loaded; reload and try again")

const historyKeep = 50

// Store owns the config file. Every writer (web admin, CLI) goes through
// Write, which takes an exclusive flock, checks the expected version, keeps
// a backup of the previous file and replaces the file atomically.
type Store struct {
	path string

	mu      sync.RWMutex
	cfg     *Config
	raw     []byte
	version string
	modTime time.Time
	loadErr error // last failed reload; the previous good config stays live

	subsMu sync.Mutex
	subs   []func(*Config)
}

func Version(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:12]
}

// Open loads path. A missing file is created from the starter config.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, []byte(Starter), 0o644); err != nil {
			return nil, fmt.Errorf("create %s: %w", path, err)
		}
		slog.Info("created starter config", "path", path)
	}
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Path() string { return s.path }

func (s *Store) historyDir() string { return filepath.Join(filepath.Dir(s.path), ".history") }

func (s *Store) reload() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	st, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	cfg, err := Parse(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modTime = st.ModTime()
	if err != nil {
		s.loadErr = err
		return err
	}
	s.cfg, s.raw, s.version, s.loadErr = cfg, raw, Version(raw), nil
	return nil
}

// Snapshot returns the live config (treat as read-only), raw bytes and version.
func (s *Store) Snapshot() (*Config, []byte, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg, s.raw, s.version
}

// LoadError is the error from the last reload, if the file on disk is bad.
func (s *Store) LoadError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadErr
}

// Subscribe registers fn to run after every successful change.
func (s *Store) Subscribe(fn func(*Config)) {
	s.subsMu.Lock()
	s.subs = append(s.subs, fn)
	s.subsMu.Unlock()
}

func (s *Store) notify() {
	cfg, _, _ := s.Snapshot()
	s.subsMu.Lock()
	subs := append([]func(*Config){}, s.subs...)
	s.subsMu.Unlock()
	for _, fn := range subs {
		fn(cfg)
	}
}

// Watch polls the file for outside edits (CLI, editor, git pull). Polling
// rather than inotify because inotify misses changes through some bind
// mounts and network filesystems.
func (s *Store) Watch(stop <-chan struct{}) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		st, err := os.Stat(s.path)
		if err != nil {
			continue
		}
		s.mu.RLock()
		same := st.ModTime().Equal(s.modTime)
		s.mu.RUnlock()
		if same {
			continue
		}
		_, _, before := s.Snapshot()
		if err := s.reload(); err != nil {
			slog.Error("config on disk is invalid; keeping the last good config", "err", err)
			continue
		}
		if _, _, after := s.Snapshot(); after != before {
			slog.Info("config reloaded from disk", "version", after)
			s.notify()
		}
	}
}

// Write replaces the file with raw if the current version is expectVersion
// (empty skips the check). raw must already be valid.
func (s *Store) Write(raw []byte, expectVersion string) (string, error) {
	if _, err := Parse(raw); err != nil {
		return "", err
	}
	unlock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock()

	current, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if expectVersion != "" && Version(current) != expectVersion {
		return "", ErrConflict
	}
	if Version(current) == Version(raw) {
		return Version(raw), nil
	}
	if len(current) > 0 {
		if err := s.backup(current); err != nil {
			return "", fmt.Errorf("backup: %w", err)
		}
	}
	if err := atomicWrite(s.path, raw); err != nil {
		return "", err
	}
	if err := s.reload(); err != nil {
		return "", err
	}
	s.notify()
	_, _, v := s.Snapshot()
	return v, nil
}

// Update applies fn to a copy of the current config and writes the result.
// The read-modify-write happens under the file lock, so concurrent CLI and
// web edits cannot lose each other's changes.
func (s *Store) Update(expectVersion string, fn func(*Config) error) (string, error) {
	for attempt := 0; ; attempt++ {
		v, err := s.update(expectVersion, fn)
		// With no pinned version (CLI), retry if someone else wrote meanwhile.
		if errors.Is(err, ErrConflict) && expectVersion == "" && attempt < 3 {
			continue
		}
		return v, err
	}
}

func (s *Store) update(expectVersion string, fn func(*Config) error) (string, error) {
	if err := s.reload(); err != nil {
		return "", fmt.Errorf("%s on disk is invalid, fix it first (or use the raw YAML editor): %w", s.path, err)
	}
	_, raw, v := s.Snapshot()
	if expectVersion != "" && v != expectVersion {
		return "", ErrConflict
	}
	cfg, err := Parse(raw)
	if err != nil {
		return "", err
	}
	if err := fn(cfg); err != nil {
		return "", err
	}
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	cfg.Normalize()
	out, err := Marshal(cfg)
	if err != nil {
		return "", err
	}
	return s.Write(out, v)
}

func (s *Store) lock() (func(), error) {
	f, err := os.OpenFile(filepath.Join(filepath.Dir(s.path), ".beacon.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func atomicWrite(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// --- history ---------------------------------------------------------------

type HistoryEntry struct {
	Name    string    `json:"name"`
	Time    time.Time `json:"time"`
	Size    int64     `json:"size"`
	Version string    `json:"version"`
}

func (s *Store) backup(raw []byte) error {
	dir := s.historyDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Nanoseconds plus the content hash: rapid scripted edits never collide.
	name := fmt.Sprintf("config-%s-%s.yaml", time.Now().UTC().Format("20060102T150405.000000000Z"), Version(raw))
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
		return err
	}
	entries, _ := s.History()
	for _, e := range entries[min(len(entries), historyKeep):] {
		os.Remove(filepath.Join(dir, e.Name))
	}
	return nil
}

// History lists backups, newest first.
func (s *Store) History() ([]HistoryEntry, error) {
	des, err := os.ReadDir(s.historyDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []HistoryEntry
	for _, de := range des {
		if !strings.HasPrefix(de.Name(), "config-") || !strings.HasSuffix(de.Name(), ".yaml") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		raw, _ := os.ReadFile(filepath.Join(s.historyDir(), de.Name()))
		out = append(out, HistoryEntry{Name: de.Name(), Time: info.ModTime().UTC(), Size: info.Size(), Version: Version(raw)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

func (s *Store) ReadBackup(name string) ([]byte, error) {
	if name != filepath.Base(name) || !strings.HasPrefix(name, "config-") {
		return nil, errors.New("bad backup name")
	}
	return os.ReadFile(filepath.Join(s.historyDir(), name))
}

// Rollback restores a backup. The current file is itself backed up first,
// so a rollback can be undone.
func (s *Store) Rollback(name string) (string, error) {
	raw, err := s.ReadBackup(name)
	if err != nil {
		return "", err
	}
	return s.Write(raw, "")
}
