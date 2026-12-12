package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"syncli/internal/state"
	"syncli/internal/syncer"
)

func TestAppRunAndSetOnUpdateNoDeadlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte("data"))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	localPath := filepath.Join(dir, "db.kdbx")

	cfgYAML := `
poll_interval: 30s
debounce: 200ms
remotes:
  nas:
    url: "` + srv.URL + `"
files:
  - name: "KeePass"
    remote: "nas"
    remote_path: "/db.kdbx"
    local_path: "` + filepath.ToSlash(localPath) + `"
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := state.Load(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := New(cfgPath, store, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	syncedCh := make(chan struct{}, 1)
	var mu sync.Mutex
	var lastSnap Snapshot

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = a.Run(ctx)
	}()

	// Register update handler concurrently (just like systray onReady does).
	a.SetOnUpdate(func(snap Snapshot) {
		mu.Lock()
		lastSnap = snap
		mu.Unlock()
		if len(snap.Files) == 1 && snap.Files[0].Kind == syncer.StatusSynced {
			select {
			case syncedCh <- struct{}{}:
			default:
			}
		}
	})

	select {
	case <-syncedCh:
	case <-time.After(5 * time.Second):
		mu.Lock()
		s := lastSnap
		mu.Unlock()
		t.Fatalf("timed out waiting for synced snapshot (possible deadlock): %+v", s)
	}

	// Verify pause toggle does not deadlock either.
	if !a.TogglePause() {
		t.Fatal("expected paused=true")
	}
	if a.TogglePause() {
		t.Fatal("expected paused=false")
	}

	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("App.Run did not exit on cancel")
	}
}
