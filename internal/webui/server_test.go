package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"syncli/internal/app"
	"syncli/internal/config"
	"syncli/internal/state"
)

func TestWebUIAuthConfigSaveAndRemoteTests(t *testing.T) {
	dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "user1" || p != "pass1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"/>`))
		case http.MethodHead:
			if r.URL.Path == "/keepass/db.kdbx" {
				w.Header().Set("ETag", `"e1"`)
				w.Header().Set("Content-Length", "1024")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer dav.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	localFile := filepath.Join(dir, "db.kdbx")

	if err := config.WriteTemplate(cfgPath); err != nil {
		t.Fatal(err)
	}
	store, err := state.Load(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	application := app.New(cfgPath, store, logger)

	mgr := NewManager(application, false)
	mgr.idleTimeout = 0 // disable idle timer during test
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer mgr.Shutdown()

	rawURL, err := mgr.EnsureRunning(ctx)
	if err != nil {
		t.Fatalf("EnsureRunning failed: %v", err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + parsed.Host
	token := parsed.Query().Get("token")
	if token == "" {
		t.Fatal("expected non-empty token")
	}

	// 1. Unauthorized index and API must fail with 401.
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token on /, got %d", resp.StatusCode)
	}

	resp, err = http.Get(baseURL + "/api/config")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token on /api/config, got %d", resp.StatusCode)
	}

	// 2. Authorized index returns HTML.
	resp, err = http.Get(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("syncli — Настройки")) {
		t.Fatalf("unexpected index response: status=%d", resp.StatusCode)
	}

	doAPI := func(method, path string, payload any) (*http.Response, []byte) {
		t.Helper()
		var rBody io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			rBody = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+path, rBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Syncli-Token", token)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, out
	}

	// 3. Test remote connection (good + bad credentials).
	res, out := doAPI(http.MethodPost, "/api/test-remote", remoteDTO{
		Name:     "nas",
		URL:      dav.URL,
		Username: "user1",
		Password: "pass1",
	})
	if res.StatusCode != http.StatusOK || !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("expected test-remote ok=true, got %d %s", res.StatusCode, string(out))
	}

	res, out = doAPI(http.MethodPost, "/api/test-remote", remoteDTO{
		Name:     "nas",
		URL:      dav.URL,
		Username: "user1",
		Password: "wrong",
	})
	if res.StatusCode != http.StatusOK || !bytes.Contains(out, []byte(`"ok":false`)) {
		t.Fatalf("expected test-remote ok=false for bad creds, got %d %s", res.StatusCode, string(out))
	}

	// 4. Test file check.
	res, out = doAPI(http.MethodPost, "/api/test-file", map[string]any{
		"remote":      remoteDTO{URL: dav.URL, Username: "user1", Password: "pass1"},
		"remote_path": "/keepass/db.kdbx",
		"local_path":  localFile,
	})
	if res.StatusCode != http.StatusOK || !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("expected test-file ok=true, got %d %s", res.StatusCode, string(out))
	}

	// 5. PUT invalid config returns 400.
	res, _ = doAPI(http.MethodPut, "/api/config", saveConfigRequest{
		PollInterval: "60s",
		Debounce:     "2s",
		BackupsKeep:  5,
		Remotes:      []remoteDTO{},
		Files:        []fileDTO{},
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty config, got %d", res.StatusCode)
	}

	// 6. PUT valid config persists standard config.yaml readable by config.Load.
	res, out = doAPI(http.MethodPut, "/api/config", saveConfigRequest{
		PollInterval: "45s",
		Debounce:     "1s",
		BackupsKeep:  7,
		Remotes: []remoteDTO{
			{Name: "nas", URL: dav.URL, Username: "user1", Password: "pass1", InsecureTLS: true},
		},
		Files: []fileDTO{
			{Name: "MyDB", Remote: "nas", RemotePath: "/keepass/db.kdbx", LocalPath: localFile},
		},
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid PUT /api/config, got %d %s", res.StatusCode, string(out))
	}

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load after webui save failed: %v", err)
	}
	if loaded.PollInterval != 45*time.Second || loaded.Debounce != time.Second {
		t.Fatalf("unexpected durations: %v / %v", loaded.PollInterval, loaded.Debounce)
	}
	if loaded.EffectiveBackupsKeep(loaded.Files[0]) != 7 {
		t.Fatalf("expected backups_keep=7, got %d", loaded.EffectiveBackupsKeep(loaded.Files[0]))
	}
	if !loaded.Remotes["nas"].InsecureTLS || loaded.Files[0].Name != "MyDB" {
		t.Fatalf("unexpected saved config: %+v", loaded)
	}

	// 7. GET /api/config reflects saved values.
	res, out = doAPI(http.MethodGet, "/api/config", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config failed: %d %s", res.StatusCode, string(out))
	}
	var got configResponse
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Remotes) != 1 || len(got.Files) != 1 || got.Files[0].Name != "MyDB" {
		t.Fatalf("unexpected GET /api/config payload: %+v", got)
	}
}

func TestWebUIIdleAutoShutdown(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte(""), 0o600)
	store, _ := state.Load(filepath.Join(dir, "state.json"))
	application := app.New(cfgPath, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	mgr := NewManager(application, false)
	mgr.idleTimeout = 80 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	u, err := mgr.EnsureRunning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)

	// Server should have shut down automatically after idle timeout.
	resp, err := http.Get(u)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("expected server to be shut down after idle timeout")
	}
}
