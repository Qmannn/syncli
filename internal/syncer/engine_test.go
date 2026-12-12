package syncer

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"syncli/internal/config"
	"syncli/internal/state"
)

type mockWebDAV struct {
	mu      sync.Mutex
	files   map[string]mockFile
	version int
	offline bool
	// optional hook called right before PUT succeeds to simulate a 412 race
	beforePut func(path string)
	server    *httptest.Server
}

type mockFile struct {
	data []byte
	etag string
}

func newMockWebDAV() *mockWebDAV {
	m := &mockWebDAV{
		files: make(map[string]mockFile),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *mockWebDAV) Close() { m.server.Close() }

func (m *mockWebDAV) SetFile(path string, data []byte) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.version++
	etag := fmt.Sprintf(`"v%d"`, m.version)
	cp := append([]byte(nil), data...)
	m.files[path] = mockFile{data: cp, etag: etag}
	return etag
}

func (m *mockWebDAV) GetFile(path string) ([]byte, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[path]
	if !ok {
		return nil, "", false
	}
	return append([]byte(nil), f.data...), f.etag, true
}

func (m *mockWebDAV) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	if m.offline {
		m.mu.Unlock()
		hj, ok := w.(http.Hijacker)
		if ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	hook := m.beforePut
	m.mu.Unlock()

	if r.Method == http.MethodPut && hook != nil {
		hook(r.URL.Path)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	switch r.Method {
	case http.MethodHead:
		f, ok := m.files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", f.etag)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(f.data)))
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		f, ok := m.files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", f.etag)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(f.data)))
		_, _ = w.Write(f.data)

	case http.MethodPut:
		if im := r.Header.Get("If-Match"); im != "" {
			f, ok := m.files[r.URL.Path]
			if !ok || f.etag != im {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		body, _ := io.ReadAll(r.Body)
		m.version++
		etag := fmt.Sprintf(`"v%d"`, m.version)
		m.files[r.URL.Path] = mockFile{data: body, etag: etag}
		// Deliberately omit ETag on PUT (like Apache/Synology mod_dav) to test Stat refresh!
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newTestEngine(t *testing.T, davURL, localPath, remotePath string, backupsKeep int) (*Engine, *state.Store, string, *[]string) {
	t.Helper()
	metaDir := t.TempDir()
	store, err := state.Load(filepath.Join(metaDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(metaDir, "backups")
	keep := backupsKeep
	cfg := &config.Config{
		PollInterval: 30 * time.Second,
		Debounce:     200 * time.Millisecond,
		BackupsKeep:  &keep,
		Remotes: map[string]config.Remote{
			"nas": {URL: davURL},
		},
		Files: []config.FileEntry{
			{
				Name:       "KeePass",
				Remote:     "nas",
				RemotePath: remotePath,
				LocalPath:  localPath,
			},
		},
	}

	var notifications []string
	var nmu sync.Mutex
	eng, err := NewEngine(cfg, store, backupDir, nil, Callbacks{
		OnNotify: func(title, msg string) {
			nmu.Lock()
			notifications = append(notifications, title+": "+msg)
			nmu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng, store, backupDir, &notifications
}

func TestBootstrapPullAndPush(t *testing.T) {
	dav := newMockWebDAV()
	defer dav.Close()

	// 1. Remote exists, local missing -> pull
	dav.SetFile("/keepass/db.kdbx", []byte("remote-v1"))
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "db.kdbx")

	eng, _, _, _ := newTestEngine(t, dav.server.URL, localPath, "/keepass/db.kdbx", 3)
	if err := eng.SyncAll(context.Background()); err != nil {
		t.Fatalf("bootstrap pull failed: %v", err)
	}
	got, err := os.ReadFile(localPath)
	if err != nil || string(got) != "remote-v1" {
		t.Fatalf("expected local remote-v1, got %q err=%v", string(got), err)
	}

	// 2. Local modified via KeePassXC safe-save (write tmp + rename) -> push
	tmp := localPath + ".tmp"
	if err := os.WriteFile(tmp, []byte("local-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, localPath); err != nil {
		t.Fatal(err)
	}
	if err := eng.SyncAll(context.Background()); err != nil {
		t.Fatalf("push failed: %v", err)
	}
	rem, _, ok := dav.GetFile("/keepass/db.kdbx")
	if !ok || string(rem) != "local-v2" {
		t.Fatalf("expected remote local-v2, got %q ok=%v", string(rem), ok)
	}
}

func TestPullCreatesAndPrunesBackups(t *testing.T) {
	dav := newMockWebDAV()
	defer dav.Close()

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "db.kdbx")
	dav.SetFile("/db.kdbx", []byte("v1"))

	eng, _, backupDir, _ := newTestEngine(t, dav.server.URL, localPath, "/db.kdbx", 2)
	tick := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	eng.now = func() time.Time {
		tick = tick.Add(time.Second)
		return tick
	}

	ctx := context.Background()
	if err := eng.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}

	for i := 2; i <= 5; i++ {
		dav.SetFile("/db.kdbx", []byte(fmt.Sprintf("v%d", i)))
		if err := eng.SyncAll(ctx); err != nil {
			t.Fatalf("pull v%d failed: %v", i, err)
		}
	}

	got, _ := os.ReadFile(localPath)
	if string(got) != "v5" {
		t.Fatalf("expected v5, got %q", string(got))
	}

	backups, err := os.ReadDir(filepath.Join(backupDir, "KeePass"))
	if err != nil {
		t.Fatalf("read backup dir: %v", err)
	}
	if len(backups) != 2 {
		t.Fatalf("expected 2 backups kept, got %d", len(backups))
	}
}

func TestConflictDetectionPauseAndResolutionByDelete(t *testing.T) {
	dav := newMockWebDAV()
	defer dav.Close()

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "db.kdbx")
	dav.SetFile("/db.kdbx", []byte("base"))

	eng, _, _, notifications := newTestEngine(t, dav.server.URL, localPath, "/db.kdbx", 3)
	ctx := context.Background()
	if err := eng.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}

	// Modify BOTH local and remote independently!
	if err := os.WriteFile(localPath, []byte("local-edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	dav.SetFile("/db.kdbx", []byte("phone-edit"))

	if err := eng.SyncAll(ctx); err != nil {
		t.Fatalf("conflict sync returned unexpected error: %v", err)
	}

	statuses := eng.Statuses()
	if statuses[0].Kind != StatusConflict {
		t.Fatalf("expected StatusConflict, got %s", statuses[0].Kind)
	}
	conflictFile := statuses[0].ConflictFile
	if conflictFile == "" {
		t.Fatal("expected non-empty ConflictFile")
	}
	conflictData, err := os.ReadFile(conflictFile)
	if err != nil || string(conflictData) != "phone-edit" {
		t.Fatalf("expected conflict file to contain phone-edit, got %q err=%v", string(conflictData), err)
	}
	if len(*notifications) != 1 {
		t.Fatalf("expected 1 notification, got %d", len(*notifications))
	}

	// While conflict file exists, remote MUST NOT be overwritten even if sync runs again.
	if err := eng.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}
	rem, _, _ := dav.GetFile("/db.kdbx")
	if string(rem) != "phone-edit" {
		t.Fatalf("remote was overwritten during active conflict! got %q", string(rem))
	}

	// Simulate user merging in KeePassXC, saving merged content, and deleting .conflict file.
	if err := os.WriteFile(localPath, []byte("merged-local+phone"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(conflictFile); err != nil {
		t.Fatal(err)
	}

	// Next sync should push merged content cleanly without looping back into conflict!
	if err := eng.SyncAll(ctx); err != nil {
		t.Fatalf("post-merge sync failed: %v", err)
	}
	if eng.Statuses()[0].Kind != StatusSynced {
		t.Fatalf("expected StatusSynced after merge, got %s (%s)", eng.Statuses()[0].Kind, eng.Statuses()[0].Message)
	}
	rem, _, _ = dav.GetFile("/db.kdbx")
	if string(rem) != "merged-local+phone" {
		t.Fatalf("expected merged content on remote, got %q", string(rem))
	}
}

func TestRace412BecomesSafeConflict(t *testing.T) {
	dav := newMockWebDAV()
	defer dav.Close()

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "db.kdbx")
	dav.SetFile("/db.kdbx", []byte("base"))

	eng, _, _, _ := newTestEngine(t, dav.server.URL, localPath, "/db.kdbx", 3)
	ctx := context.Background()
	if err := eng.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}

	// Local edits, AND right before PUT lands, another device updates remote!
	if err := os.WriteFile(localPath, []byte("pc-edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	fired := false
	dav.beforePut = func(path string) {
		if !fired {
			fired = true
			dav.SetFile(path, []byte("phone-race-edit"))
		}
	}

	if err := eng.SyncAll(ctx); err != nil {
		t.Fatalf("unexpected error on 412 handling: %v", err)
	}
	st := eng.Statuses()[0]
	if st.Kind != StatusConflict {
		t.Fatalf("expected StatusConflict on 412 race, got %s", st.Kind)
	}
	rem, _, _ := dav.GetFile("/db.kdbx")
	if string(rem) != "phone-race-edit" {
		t.Fatalf("remote should remain untouched as phone-race-edit, got %q", string(rem))
	}
	cData, _ := os.ReadFile(st.ConflictFile)
	if string(cData) != "phone-race-edit" {
		t.Fatalf("conflict file should hold phone-race-edit, got %q", string(cData))
	}
}

func TestOfflineThenRecoverPush(t *testing.T) {
	dav := newMockWebDAV()
	defer dav.Close()

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "db.kdbx")
	dav.SetFile("/db.kdbx", []byte("v1"))

	eng, _, _, _ := newTestEngine(t, dav.server.URL, localPath, "/db.kdbx", 3)
	ctx := context.Background()
	if err := eng.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}

	// NAS goes offline while user edits passwords locally.
	dav.mu.Lock()
	dav.offline = true
	dav.mu.Unlock()
	if err := os.WriteFile(localPath, []byte("offline-edit"), 0o600); err != nil {
		t.Fatal(err)
	}

	_ = eng.SyncAll(ctx)
	if eng.Statuses()[0].Kind != StatusOffline {
		t.Fatalf("expected StatusOffline, got %s (%s)", eng.Statuses()[0].Kind, eng.Statuses()[0].Message)
	}

	// NAS comes back online -> local edit pushes automatically.
	dav.mu.Lock()
	dav.offline = false
	dav.mu.Unlock()

	if err := eng.SyncAll(ctx); err != nil {
		t.Fatalf("recovery sync failed: %v", err)
	}
	if eng.Statuses()[0].Kind != StatusSynced {
		t.Fatalf("expected StatusSynced, got %s", eng.Statuses()[0].Kind)
	}
	rem, _, _ := dav.GetFile("/db.kdbx")
	if string(rem) != "offline-edit" {
		t.Fatalf("expected remote offline-edit, got %q", string(rem))
	}
}

func TestFileWatcherSafeSaveAutoPush(t *testing.T) {
	dav := newMockWebDAV()
	defer dav.Close()

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "db.kdbx")
	dav.SetFile("/db.kdbx", []byte("initial"))

	eng, _, _, _ := newTestEngine(t, dav.server.URL, localPath, "/db.kdbx", 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = eng.Run(ctx)
	}()

	// Wait for initial pull.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(localPath); err == nil && string(data) == "initial" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Perform KeePassXC-style safe-save (write tmp + rename over target).
	tmp := localPath + ".keepass.tmp"
	if err := os.WriteFile(tmp, []byte("saved-via-watcher"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, localPath); err != nil {
		t.Fatal(err)
	}

	// Assert remote receives the update automatically via watcher.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rem, _, ok := dav.GetFile("/db.kdbx"); ok && string(rem) == "saved-via-watcher" {
			cancel()
			<-done
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	rem, _, _ := dav.GetFile("/db.kdbx")
	t.Fatalf("timed out waiting for watcher push; remote has %q", string(rem))
}
