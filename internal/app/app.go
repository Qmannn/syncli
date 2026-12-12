package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"syncli/internal/config"
	"syncli/internal/notify"
	"syncli/internal/state"
	"syncli/internal/syncer"
)

type Snapshot struct {
	Paused    bool
	ConfigErr string
	Files     []syncer.FileStatus
}

type App struct {
	configPath string
	logPath    string
	backupDir  string
	store      *state.Store
	logger     *slog.Logger

	mu           sync.RWMutex
	reloadMu     sync.Mutex
	lastCfgHash  string
	engine       *syncer.Engine
	engineCancel context.CancelFunc
	engineDone   chan struct{}
	paused       bool
	configErr    string
	onUpdate     func(Snapshot)
}

func New(configPath string, store *state.Store, logger *slog.Logger) *App {
	return &App{
		configPath: configPath,
		logPath:    config.LogPath(configPath),
		backupDir:  config.BackupDir(configPath),
		store:      store,
		logger:     logger,
	}
}

func (a *App) ConfigPath() string  { return a.configPath }
func (a *App) LogPath() string     { return a.logPath }
func (a *App) Logger() *slog.Logger { return a.logger }

func (a *App) SetOnUpdate(fn func(Snapshot)) {
	a.mu.Lock()
	a.onUpdate = fn
	a.mu.Unlock()
	a.emit()
}

func (a *App) Snapshot() Snapshot {
	a.mu.RLock()
	paused := a.paused
	cfgErr := a.configErr
	eng := a.engine
	a.mu.RUnlock()

	snap := Snapshot{
		Paused:    paused,
		ConfigErr: cfgErr,
	}
	if eng != nil {
		snap.Files = eng.Statuses()
	}
	return snap
}

// Run loads config, starts the sync engine, and watches config.yaml for hot-reloads.
func (a *App) Run(ctx context.Context) error {
	// If config doesn't exist yet on first launch, create a starter template so user can open & edit it.
	if _, err := os.Stat(a.configPath); os.IsNotExist(err) {
		if wErr := config.WriteTemplate(a.configPath); wErr == nil {
			a.logger.Info("created template config", "path", a.configPath)
		}
	}

	a.reload(ctx)
	defer a.stopEngine()

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		a.logger.Warn("cannot watch config file for changes", "err", err)
		<-ctx.Done()
		return nil
	}
	defer watcher.Close()

	cfgDir := filepath.Dir(a.configPath)
	_ = os.MkdirAll(cfgDir, 0o700)
	if err := watcher.Add(cfgDir); err != nil {
		a.logger.Warn("cannot watch config directory", "dir", cfgDir, "err", err)
		<-ctx.Done()
		return nil
	}

	var reloadTimer *time.Timer
	var timerMu sync.Mutex
	scheduleReload := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if reloadTimer != nil {
			reloadTimer.Reset(600 * time.Millisecond)
			return
		}
		reloadTimer = time.AfterFunc(600*time.Millisecond, func() {
			if ctx.Err() != nil {
				return
			}
			a.logger.Info("config file changed, reloading", "path", a.configPath)
			a.reload(ctx)
		})
	}

	targetNorm := normPath(a.configPath)
	for {
		select {
		case <-ctx.Done():
			timerMu.Lock()
			if reloadTimer != nil {
				reloadTimer.Stop()
			}
			timerMu.Unlock()
			return nil
		case ev, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			if normPath(ev.Name) == targetNorm {
				scheduleReload()
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			a.logger.Warn("config watcher error", "err", err)
		}
	}
}

// ReloadNow reloads config.yaml immediately (safe to call concurrently with the config watcher).
func (a *App) ReloadNow(parentCtx context.Context) {
	a.reload(parentCtx)
}

func (a *App) reload(parentCtx context.Context) {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	rawBytes, readErr := os.ReadFile(a.configPath)
	rawHash := ""
	if readErr == nil {
		sum := sha256.Sum256(rawBytes)
		rawHash = hex.EncodeToString(sum[:])
		if rawHash == a.lastCfgHash && a.engine != nil && a.configErr == "" {
			return
		}
	}

	cfg, err := config.Load(a.configPath)
	if err != nil {
		a.logger.Error("config load failed", "path", a.configPath, "err", err)
		a.mu.Lock()
		a.configErr = err.Error()
		a.mu.Unlock()
		a.lastCfgHash = ""
		a.emit()
		return
	}

	eng, err := syncer.NewEngine(cfg, a.store, a.backupDir, a.logger, syncer.Callbacks{
		OnStatusChange: func([]syncer.FileStatus) {
			a.emit()
		},
		OnNotify: func(title, message string) {
			notify.Send(title, message)
		},
	})
	if err != nil {
		a.logger.Error("sync engine init failed", "err", err)
		a.mu.Lock()
		a.configErr = err.Error()
		a.mu.Unlock()
		a.lastCfgHash = ""
		a.emit()
		return
	}

	a.stopEngine()

	a.mu.Lock()
	paused := a.paused
	engCtx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	a.engine = eng
	a.engineCancel = cancel
	a.engineDone = done
	a.configErr = ""
	a.mu.Unlock()
	a.lastCfgHash = rawHash

	// Set initial pause state outside a.mu because SetPaused triggers OnStatusChange -> emit().
	if paused {
		eng.SetPaused(true)
	}

	go func() {
		defer close(done)
		_ = eng.Run(engCtx)
	}()

	a.logger.Info("sync engine started", "files", len(cfg.Files))
	a.emit()
}

func (a *App) stopEngine() {
	a.mu.Lock()
	cancel := a.engineCancel
	done := a.engineDone
	a.engineCancel = nil
	a.engineDone = nil
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// SyncNow triggers a manual sync of all files and returns a channel closed when done.
func (a *App) SyncNow(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	a.mu.RLock()
	eng := a.engine
	a.mu.RUnlock()
	if eng == nil {
		a.logger.Warn("manual sync skipped: engine not initialized")
		close(done)
		return done
	}
	a.logger.Info("manual sync requested")
	go func() {
		defer close(done)
		if err := eng.SyncAllManual(ctx); err != nil {
			a.logger.Warn("manual sync finished with errors", "err", err)
		} else {
			a.logger.Info("manual sync finished")
		}
	}()
	return done
}

func (a *App) TogglePause() bool {
	a.mu.Lock()
	a.paused = !a.paused
	p := a.paused
	eng := a.engine
	a.mu.Unlock()

	if eng != nil {
		eng.SetPaused(p)
	}
	a.logger.Info("pause toggled", "paused", p)
	a.emit()
	return p
}

func (a *App) ResolveConflict(ctx context.Context, key string) {
	a.mu.RLock()
	eng := a.engine
	a.mu.RUnlock()
	if eng == nil {
		return
	}
	go func() {
		_ = eng.ResolveConflict(ctx, key)
	}()
}

func (a *App) emit() {
	a.mu.RLock()
	fn := a.onUpdate
	a.mu.RUnlock()
	if fn != nil {
		fn(a.Snapshot())
	}
}

func normPath(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}
