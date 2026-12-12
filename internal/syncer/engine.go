package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"syncli/internal/config"
	"syncli/internal/state"
	"syncli/internal/webdav"
)

type StatusKind string

const (
	StatusIdle     StatusKind = "idle"
	StatusSyncing  StatusKind = "syncing"
	StatusSynced   StatusKind = "synced"
	StatusOffline  StatusKind = "offline"
	StatusConflict StatusKind = "conflict"
	StatusError    StatusKind = "error"
)

type FileStatus struct {
	Name         string
	Key          string
	LocalPath    string
	RemotePath   string
	Kind         StatusKind
	Message      string
	LastSync     time.Time
	ConflictFile string
}

type Callbacks struct {
	OnStatusChange func([]FileStatus)
	OnNotify       func(title, message string)
}

type Engine struct {
	cfg       *config.Config
	store     *state.Store
	backupDir string
	logger    *slog.Logger
	cb        Callbacks
	clients   map[string]*webdav.Client

	mu       sync.RWMutex
	paused   bool
	statuses map[string]FileStatus
	fileMu   map[string]*sync.Mutex
	order    []string

	now func() time.Time
}

func NewEngine(cfg *config.Config, store *state.Store, backupDir string, logger *slog.Logger, cb Callbacks) (*Engine, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	clients := make(map[string]*webdav.Client, len(cfg.Remotes))
	for name, r := range cfg.Remotes {
		cl, err := webdav.NewClient(r.URL, r.Username, r.Password, r.InsecureTLS)
		if err != nil {
			return nil, fmt.Errorf("init remote %q: %w", name, err)
		}
		clients[name] = cl
	}

	e := &Engine{
		cfg:       cfg,
		store:     store,
		backupDir: backupDir,
		logger:    logger,
		cb:        cb,
		clients:   clients,
		statuses:  make(map[string]FileStatus, len(cfg.Files)),
		fileMu:    make(map[string]*sync.Mutex, len(cfg.Files)),
		order:     make([]string, 0, len(cfg.Files)),
		now:       time.Now,
	}

	for _, f := range cfg.Files {
		k := f.Key()
		e.order = append(e.order, k)
		e.fileMu[k] = &sync.Mutex{}

		st, _ := store.Get(k)
		fs := FileStatus{
			Name:         f.Name,
			Key:          k,
			LocalPath:    f.LocalPath,
			RemotePath:   f.RemotePath,
			Kind:         StatusIdle,
			LastSync:     st.LastSync,
			ConflictFile: st.ConflictFile,
		}
		if st.ConflictFile != "" {
			if _, err := os.Stat(st.ConflictFile); err == nil {
				fs.Kind = StatusConflict
				fs.Message = "Есть конфликтный файл: " + filepath.Base(st.ConflictFile)
			}
		} else if !st.LastSync.IsZero() {
			fs.Kind = StatusSynced
			fs.Message = "Синхронизировано"
		}
		e.statuses[k] = fs
	}

	return e, nil
}

func (e *Engine) SetPaused(p bool) {
	e.mu.Lock()
	e.paused = p
	e.mu.Unlock()
	e.emitStatus()
}

func (e *Engine) IsPaused() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.paused
}

func (e *Engine) Statuses() []FileStatus {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]FileStatus, 0, len(e.order))
	for _, k := range e.order {
		out = append(out, e.statuses[k])
	}
	return out
}

// SyncAll synchronizes every configured file once.
func (e *Engine) SyncAll(ctx context.Context) error {
	return e.syncAll(ctx, false)
}

// SyncAllManual synchronizes every configured file once and logs per-file results even when up to date.
func (e *Engine) SyncAllManual(ctx context.Context) error {
	return e.syncAll(ctx, true)
}

func (e *Engine) syncAll(ctx context.Context, manual bool) error {
	var errs []error
	for _, f := range e.cfg.Files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := e.syncFile(ctx, f, false, manual); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Name, err))
		}
	}
	return errors.Join(errs...)
}

// ResolveConflict marks the conflict for key as resolved by the user and pushes the local file.
func (e *Engine) ResolveConflict(ctx context.Context, key string) error {
	for _, f := range e.cfg.Files {
		if f.Key() == key {
			return e.syncFile(ctx, f, true, true)
		}
	}
	return fmt.Errorf("unknown file key %q", key)
}

// Run starts file watchers and polling loops until ctx is canceled.
func (e *Engine) Run(ctx context.Context) error {
	// Initial sync immediately on startup.
	if !e.IsPaused() {
		_ = e.SyncAll(ctx)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		e.logger.Warn("failed to create file watcher, falling back to polling only", "err", err)
	} else {
		defer watcher.Close()
		watchedDirs := make(map[string]struct{})
		for _, f := range e.cfg.Files {
			dir := filepath.Dir(f.LocalPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				e.logger.Warn("cannot create local dir for watching", "dir", dir, "err", err)
				continue
			}
			normDir := normalizePathForMatch(dir)
			if _, ok := watchedDirs[normDir]; !ok {
				if err := watcher.Add(dir); err != nil {
					e.logger.Warn("cannot watch directory", "dir", dir, "err", err)
				} else {
					watchedDirs[normDir] = struct{}{}
					e.logger.Info("watching directory", "dir", dir)
				}
			}
		}
	}

	var wg sync.WaitGroup

	// Per-file polling goroutines.
	for _, f := range e.cfg.Files {
		entry := f
		interval := e.cfg.EffectivePollInterval(entry)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if e.IsPaused() {
						continue
					}
					_ = e.SyncFile(ctx, entry, false)
				}
			}
		}()
	}

	// File watcher loop with per-file debounce.
	if watcher != nil {
		debounce := e.cfg.EffectiveDebounce()
		var timerMu sync.Mutex
		timers := make(map[string]*time.Timer)

		scheduleSync := func(entry config.FileEntry) {
			key := entry.Key()
			timerMu.Lock()
			defer timerMu.Unlock()
			if t, ok := timers[key]; ok {
				t.Reset(debounce)
				return
			}
			timers[key] = time.AfterFunc(debounce, func() {
				if ctx.Err() != nil || e.IsPaused() {
					return
				}
				e.logger.Info("local change detected, syncing", "file", entry.Name)
				_ = e.SyncFile(ctx, entry, false)
			})
		}

		defer func() {
			timerMu.Lock()
			for _, t := range timers {
				t.Stop()
			}
			timerMu.Unlock()
		}()

		for {
			select {
			case <-ctx.Done():
				wg.Wait()
				return nil
			case ev, ok := <-watcher.Events:
				if !ok {
					wg.Wait()
					return nil
				}
				if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
					continue
				}
				evPath := normalizePathForMatch(ev.Name)
				for _, entry := range e.cfg.Files {
					if normalizePathForMatch(entry.LocalPath) == evPath {
						scheduleSync(entry)
						continue
					}
					// Also trigger when user deletes the .conflict file after merging!
					if st, ok := e.store.Get(entry.Key()); ok && st.ConflictFile != "" {
						if normalizePathForMatch(st.ConflictFile) == evPath && ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
							scheduleSync(entry)
						}
					}
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					wg.Wait()
					return nil
				}
				e.logger.Warn("file watcher error", "err", err)
			}
		}
	}

	<-ctx.Done()
	wg.Wait()
	return nil
}

// SyncFile performs a safe 3-way sync for a single file entry.
func (e *Engine) SyncFile(ctx context.Context, entry config.FileEntry, forceResolveConflict bool) error {
	return e.syncFile(ctx, entry, forceResolveConflict, false)
}

func (e *Engine) syncFile(ctx context.Context, entry config.FileEntry, forceResolveConflict, manual bool) error {
	key := entry.Key()
	fmu := e.fileMu[key]
	if fmu == nil {
		fmu = &sync.Mutex{}
	}
	fmu.Lock()
	defer fmu.Unlock()

	client, ok := e.clients[entry.Remote]
	if !ok {
		err := fmt.Errorf("remote %q not found", entry.Remote)
		e.setStatus(key, StatusError, err.Error(), "", time.Time{})
		return err
	}

	prevKind := e.getStatusKind(key)
	st, hasState := e.store.Get(key)

	// Step 1: Check existing conflict gate.
	if st.ConflictFile != "" {
		_, statErr := os.Stat(st.ConflictFile)
		conflictExists := statErr == nil

		if conflictExists && !forceResolveConflict {
			e.setStatus(key, StatusConflict, "Есть конфликтный файл: "+filepath.Base(st.ConflictFile), st.ConflictFile, st.LastSync)
			return nil
		}

		if forceResolveConflict {
			e.logger.Info("conflict marked resolved by user", "file", entry.Name)
		} else {
			e.logger.Info("conflict file removed, resuming sync", "file", entry.Name, "conflict_file", st.ConflictFile)
		}

		// Advance expected remote version to the conflicted remote version so the
		// user's merged local file can be uploaded cleanly (unless a 3rd remote edit occurred).
		st.RemoteETag = st.ConflictRemoteETag
		st.RemoteFingerprint = st.ConflictRemoteFP
		st.ConflictFile = ""
		st.ConflictRemoteETag = ""
		st.ConflictRemoteFP = ""
		// Force localChanged=true by clearing LocalSHA256 if needed? No: if user merged
		// and saved, local SHA changed; even if they kept their original local file as-is
		// and deleted the conflict copy, they explicitly chose their local version!
		st.LocalSHA256 = ""
		if err := e.store.Set(key, st); err != nil {
			e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
			return err
		}
		hasState = true
	}

	e.setStatus(key, StatusSyncing, "Синхронизация...", "", st.LastSync)

	// Step 2: Inspect local file.
	localExists := true
	localSHA, localSize, err := FileSHA256(entry.LocalPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			localExists = false
		} else {
			e.logger.Error("read local file failed", "file", entry.Name, "err", err)
			e.setStatus(key, StatusError, "Ошибка чтения файла: "+err.Error(), "", st.LastSync)
			return err
		}
	}

	// Step 3: Inspect remote file.
	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	meta, err := client.Stat(syncCtx, entry.RemotePath)
	if err != nil {
		if webdav.IsNetworkError(err) {
			e.logger.Warn("remote unreachable (offline)", "file", entry.Name, "err", err)
			e.setStatus(key, StatusOffline, "Нет связи с NAS", "", st.LastSync)
			return err
		}
		e.logger.Error("remote stat failed", "file", entry.Name, "err", err)
		e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		if prevKind != StatusError {
			e.notify("syncli: ошибка "+entry.Name, err.Error())
		}
		return err
	}

	// Step 4: Bootstrap (first sync without prior state).
	if !hasState || (st.LocalSHA256 == "" && st.RemoteFingerprint == "") {
		switch {
		case !localExists && !meta.Exists:
			e.setStatus(key, StatusIdle, "Файл пока не существует", "", st.LastSync)
			return nil
		case !localExists && meta.Exists:
			return e.pull(syncCtx, client, entry, key, st, false)
		case localExists && !meta.Exists:
			return e.push(syncCtx, client, entry, key, st, localSHA, localSize, "")
		default:
			// Both exist with no state: download to temp and compare content.
			return e.reconcileBothExist(syncCtx, client, entry, key, st, localSHA, meta, prevKind)
		}
	}

	// Step 5: Normal 3-way check.
	if !localExists && !meta.Exists {
		e.setStatus(key, StatusIdle, "Файл отсутствует локально и на NAS", "", st.LastSync)
		return nil
	}
	if !localExists && meta.Exists {
		e.logger.Info("local file missing, pulling from remote", "file", entry.Name)
		return e.pull(syncCtx, client, entry, key, st, false)
	}
	if localExists && !meta.Exists {
		e.logger.Warn("remote file missing, pushing local copy", "file", entry.Name)
		return e.push(syncCtx, client, entry, key, st, localSHA, localSize, "")
	}

	localChanged := localSHA != st.LocalSHA256
	remoteChanged := meta.Fingerprint() != st.RemoteFingerprint

	switch {
	case !localChanged && !remoteChanged:
		now := e.now()
		if manual {
			e.logger.Info("file is up to date", "file", entry.Name, "etag", meta.ETag)
		}
		e.setStatus(key, StatusSynced, "Синхронизировано", "", now)
		return nil

	case localChanged && !remoteChanged:
		err := e.push(syncCtx, client, entry, key, st, localSHA, localSize, st.RemoteETag)
		if errors.Is(err, webdav.ErrPreconditionFailed) {
			e.logger.Warn("concurrent modification detected on upload (412), checking conflict", "file", entry.Name)
			freshMeta, statErr := client.Stat(syncCtx, entry.RemotePath)
			if statErr != nil {
				e.setStatus(key, StatusError, statErr.Error(), "", st.LastSync)
				return statErr
			}
			return e.reconcileBothExist(syncCtx, client, entry, key, st, localSHA, freshMeta, prevKind)
		}
		return err

	case !localChanged && remoteChanged:
		return e.pull(syncCtx, client, entry, key, st, true)

	default:
		// Both changed since last sync!
		return e.reconcileBothExist(syncCtx, client, entry, key, st, localSHA, meta, prevKind)
	}
}

func (e *Engine) pull(ctx context.Context, client *webdav.Client, entry config.FileEntry, key string, st state.FileState, makeBackup bool) error {
	tmpFile, tmpPath, err := createTempNear(entry.LocalPath)
	if err != nil {
		e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	meta, err := client.Download(ctx, entry.RemotePath, io.MultiWriter(tmpFile, h))
	closeErr := tmpFile.Close()
	if err != nil {
		if webdav.IsNetworkError(err) {
			e.setStatus(key, StatusOffline, "Нет связи с NAS", "", st.LastSync)
		} else {
			e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		}
		return err
	}
	if closeErr != nil {
		e.setStatus(key, StatusError, closeErr.Error(), "", st.LastSync)
		return closeErr
	}

	downloadedSHA := hex.EncodeToString(h.Sum(nil))
	now := e.now()

	// If content is actually identical to current local file, skip replacing to avoid triggering KeePassXC reload.
	if st.LocalSHA256 != "" && downloadedSHA == st.LocalSHA256 {
		if curSHA, _, err := FileSHA256(entry.LocalPath); err == nil && curSHA == downloadedSHA {
			newState := state.FileState{
				LocalSHA256:       downloadedSHA,
				RemoteETag:        meta.ETag,
				RemoteFingerprint: meta.Fingerprint(),
				RemoteModTime:     meta.LastModified,
				RemoteSize:        meta.Size,
				LastSync:          now,
			}
			if err := e.store.Set(key, newState); err != nil {
				e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
				return err
			}
			e.logger.Info("remote metadata changed but content identical", "file", entry.Name)
			e.setStatus(key, StatusSynced, "Синхронизировано", "", now)
			return nil
		}
	}

	if makeBackup {
		keep := e.cfg.EffectiveBackupsKeep(entry)
		if err := CreateBackup(entry.LocalPath, e.backupDir, entry.Name, keep, now); err != nil {
			e.logger.Warn("failed to create local backup before pull", "file", entry.Name, "err", err)
		}
	}

	if err := AtomicReplace(tmpPath, entry.LocalPath); err != nil {
		e.logger.Error("atomic replace failed", "file", entry.Name, "err", err)
		e.setStatus(key, StatusError, "Не удалось обновить файл: "+err.Error(), "", st.LastSync)
		return err
	}
	cleanupTmp = false

	newState := state.FileState{
		LocalSHA256:       downloadedSHA,
		RemoteETag:        meta.ETag,
		RemoteFingerprint: meta.Fingerprint(),
		RemoteModTime:     meta.LastModified,
		RemoteSize:        meta.Size,
		LastSync:          now,
	}
	if err := e.store.Set(key, newState); err != nil {
		e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		return err
	}

	e.logger.Info("pulled remote file", "file", entry.Name, "size", meta.Size, "etag", meta.ETag)
	e.setStatus(key, StatusSynced, "Синхронизировано", "", now)
	return nil
}

func (e *Engine) push(ctx context.Context, client *webdav.Client, entry config.FileEntry, key string, st state.FileState, localSHA string, localSize int64, ifMatchETag string) error {
	f, err := os.Open(entry.LocalPath)
	if err != nil {
		e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		return err
	}
	defer f.Close()

	meta, err := client.Upload(ctx, entry.RemotePath, f, localSize, ifMatchETag)
	if err != nil {
		if errors.Is(err, webdav.ErrPreconditionFailed) {
			return err
		}
		if webdav.IsNetworkError(err) {
			e.setStatus(key, StatusOffline, "Нет связи с NAS", "", st.LastSync)
		} else {
			e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		}
		return err
	}

	now := e.now()
	newState := state.FileState{
		LocalSHA256:       localSHA,
		RemoteETag:        meta.ETag,
		RemoteFingerprint: meta.Fingerprint(),
		RemoteModTime:     meta.LastModified,
		RemoteSize:        meta.Size,
		LastSync:          now,
	}
	if err := e.store.Set(key, newState); err != nil {
		e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		return err
	}

	e.logger.Info("pushed local file", "file", entry.Name, "size", localSize, "etag", meta.ETag)
	e.setStatus(key, StatusSynced, "Синхронизировано", "", now)
	return nil
}

func (e *Engine) reconcileBothExist(ctx context.Context, client *webdav.Client, entry config.FileEntry, key string, st state.FileState, localSHA string, meta webdav.RemoteMeta, prevKind StatusKind) error {
	tmpFile, tmpPath, err := createTempNear(entry.LocalPath)
	if err != nil {
		e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	dlMeta, err := client.Download(ctx, entry.RemotePath, io.MultiWriter(tmpFile, h))
	closeErr := tmpFile.Close()
	if err != nil {
		if webdav.IsNetworkError(err) {
			e.setStatus(key, StatusOffline, "Нет связи с NAS", "", st.LastSync)
		} else {
			e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
		}
		return err
	}
	if closeErr != nil {
		e.setStatus(key, StatusError, closeErr.Error(), "", st.LastSync)
		return closeErr
	}

	if dlMeta.Fingerprint() != "" {
		meta = dlMeta
	}
	remoteSHA := hex.EncodeToString(h.Sum(nil))
	now := e.now()

	if remoteSHA == localSHA {
		newState := state.FileState{
			LocalSHA256:       localSHA,
			RemoteETag:        meta.ETag,
			RemoteFingerprint: meta.Fingerprint(),
			RemoteModTime:     meta.LastModified,
			RemoteSize:        meta.Size,
			LastSync:          now,
		}
		if err := e.store.Set(key, newState); err != nil {
			e.setStatus(key, StatusError, err.Error(), "", st.LastSync)
			return err
		}
		e.logger.Info("local and remote files are identical, state initialized", "file", entry.Name)
		e.setStatus(key, StatusSynced, "Синхронизировано", "", now)
		return nil
	}

	conflictPath := ConflictPath(entry.LocalPath, now)
	if err := AtomicReplace(tmpPath, conflictPath); err != nil {
		e.setStatus(key, StatusError, "Не удалось сохранить конфликтную копию: "+err.Error(), "", st.LastSync)
		return err
	}
	cleanupTmp = false

	st.ConflictFile = conflictPath
	st.ConflictRemoteETag = meta.ETag
	st.ConflictRemoteFP = meta.Fingerprint()
	if err := e.store.Set(key, st); err != nil {
		e.setStatus(key, StatusError, err.Error(), conflictPath, st.LastSync)
		return err
	}

	msg := "Конфликт! Сохранена копия: " + filepath.Base(conflictPath)
	e.logger.Warn("sync conflict detected", "file", entry.Name, "conflict_file", conflictPath)
	e.setStatus(key, StatusConflict, msg, conflictPath, st.LastSync)
	if prevKind != StatusConflict {
		e.notify(
			"syncli: конфликт "+entry.Name,
			fmt.Sprintf("Файл изменён и локально, и на NAS. Копия сохранена как %s — объедините в KeePassXC и удалите конфликтный файл.", filepath.Base(conflictPath)),
		)
	}
	return nil
}

func (e *Engine) getStatusKind(key string) StatusKind {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.statuses[key].Kind
}

func (e *Engine) setStatus(key string, kind StatusKind, msg, conflictFile string, lastSync time.Time) {
	e.mu.Lock()
	cur := e.statuses[key]
	cur.Kind = kind
	cur.Message = msg
	cur.ConflictFile = conflictFile
	if !lastSync.IsZero() {
		cur.LastSync = lastSync
	}
	e.statuses[key] = cur
	e.mu.Unlock()
	e.emitStatus()
}

func (e *Engine) emitStatus() {
	if e.cb.OnStatusChange != nil {
		e.cb.OnStatusChange(e.Statuses())
	}
}

func (e *Engine) notify(title, msg string) {
	if e.cb.OnNotify != nil {
		e.cb.OnNotify(title, msg)
	}
}

func normalizePathForMatch(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}
