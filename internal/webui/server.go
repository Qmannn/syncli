package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"syncli/internal/app"
	"syncli/internal/autostart"
	"syncli/internal/config"
	"syncli/internal/open"
	"syncli/internal/syncer"
	"syncli/internal/webdav"
)

//go:embed index.html
var indexHTML []byte

const defaultIdleTimeout = 15 * time.Minute

// Manager lazily runs a loopback-only HTTP settings UI on demand and shuts it down after idle timeout.
type Manager struct {
	application  *app.App
	customConfig bool
	idleTimeout  time.Duration

	mu        sync.Mutex
	server    *http.Server
	url       string
	token     string
	idleTimer *time.Timer
	parentCtx context.Context
}

func NewManager(application *app.App, customConfig bool) *Manager {
	return &Manager{
		application:  application,
		customConfig: customConfig,
		idleTimeout:  defaultIdleTimeout,
	}
}

// Open starts the loopback server if not already running and opens the settings page in the default browser.
func (m *Manager) Open(ctx context.Context) error {
	url, err := m.EnsureRunning(ctx)
	if err != nil {
		return err
	}
	m.logger().Info("webui: opening settings in browser", "url", stripToken(url))
	return open.URL(url)
}

// EnsureRunning starts the loopback HTTP server if needed and returns the tokenized settings URL.
func (m *Manager) EnsureRunning(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.server != nil && m.url != "" {
		m.resetIdleLocked()
		return m.url, nil
	}

	token, err := generateToken()
	if err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen loopback: %w", err)
	}

	mux := http.NewServeMux()
	m.registerRoutes(mux)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	m.server = srv
	m.token = token
	m.parentCtx = ctx
	m.url = fmt.Sprintf("http://%s/?token=%s", ln.Addr().String(), token)
	m.resetIdleLocked()

	go func() {
		m.logger().Info("webui: server started", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.logger().Warn("webui: server stopped with error", "err", err)
		}
	}()

	go func() {
		<-ctx.Done()
		m.Shutdown()
	}()

	return m.url, nil
}

// Shutdown stops the local HTTP server if running and releases the port.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	srv := m.server
	timer := m.idleTimer
	m.server = nil
	m.url = ""
	m.token = ""
	m.idleTimer = nil
	m.mu.Unlock()

	if timer != nil {
		timer.Stop()
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		m.logger().Info("webui: server stopped")
	}
}

func (m *Manager) resetIdleLocked() {
	if m.idleTimeout <= 0 {
		return
	}
	if m.idleTimer != nil {
		m.idleTimer.Reset(m.idleTimeout)
		return
	}
	m.idleTimer = time.AfterFunc(m.idleTimeout, func() {
		m.logger().Info("webui: idle timeout reached, shutting down server")
		m.Shutdown()
	})
}

func (m *Manager) touchIdle() {
	m.mu.Lock()
	if m.server != nil {
		m.resetIdleLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) checkToken(given string) bool {
	m.mu.Lock()
	expected := m.token
	m.mu.Unlock()
	if expected == "" || len(given) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(given), []byte(expected)) == 1
}

func (m *Manager) logger() *slog.Logger {
	if m.application != nil && m.application.Logger() != nil {
		return m.application.Logger()
	}
	return slog.Default()
}

func (m *Manager) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/", m.handleIndex)
	mux.HandleFunc("/api/config", m.withAuth(m.handleConfig))
	mux.HandleFunc("/api/test-remote", m.withAuth(m.handleTestRemote))
	mux.HandleFunc("/api/test-file", m.withAuth(m.handleTestFile))
	mux.HandleFunc("/api/autostart", m.withAuth(m.handleAutostart))
	mux.HandleFunc("/api/pick-file", m.withAuth(m.handlePickFile))
	mux.HandleFunc("/api/sync-now", m.withAuth(m.handleSyncNow))
}

func (m *Manager) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if !m.checkToken(r.URL.Query().Get("token")) {
		http.Error(w, "Unauthorized: откройте настройки из трея syncli.", http.StatusUnauthorized)
		return
	}
	m.touchIdle()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(indexHTML)
}

func (m *Manager) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !m.checkToken(r.Header.Get("X-Syncli-Token")) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		m.touchIdle()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next(w, r)
	}
}

type remoteDTO struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	InsecureTLS bool   `json:"insecure_tls"`
}

type fileDTO struct {
	Name         string `json:"name"`
	Remote       string `json:"remote"`
	RemotePath   string `json:"remote_path"`
	LocalPath    string `json:"local_path"`
	PollInterval string `json:"poll_interval,omitempty"`
	BackupsKeep  *int   `json:"backups_keep,omitempty"`
}

type statusDTO struct {
	Name         string `json:"name"`
	LocalPath    string `json:"local_path"`
	RemotePath   string `json:"remote_path"`
	Kind         string `json:"kind"`
	Message      string `json:"message"`
	LastSync     string `json:"last_sync"`
	ConflictFile string `json:"conflict_file,omitempty"`
}

type autostartDTO struct {
	Enabled bool   `json:"enabled"`
	Target  string `json:"target"`
	Detail  string `json:"detail"`
	Error   string `json:"error,omitempty"`
}

type configResponse struct {
	ConfigPath   string       `json:"config_path"`
	PollInterval string       `json:"poll_interval"`
	Debounce     string       `json:"debounce"`
	BackupsKeep  int          `json:"backups_keep"`
	Remotes      []remoteDTO  `json:"remotes"`
	Files        []fileDTO    `json:"files"`
	Statuses     []statusDTO  `json:"statuses"`
	Autostart    autostartDTO `json:"autostart"`
	ConfigError  string       `json:"config_error,omitempty"`
	Paused       bool         `json:"paused"`
}

type saveConfigRequest struct {
	PollInterval string      `json:"poll_interval"`
	Debounce     string      `json:"debounce"`
	BackupsKeep  int         `json:"backups_keep"`
	Remotes      []remoteDTO `json:"remotes"`
	Files        []fileDTO   `json:"files"`
}

func (m *Manager) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		m.handleGetConfig(w)
	case http.MethodPut:
		m.handleSaveConfig(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (m *Manager) handleGetConfig(w http.ResponseWriter) {
	cfgPath := m.application.ConfigPath()
	cfg, err := config.LoadRaw(cfgPath)
	parseErr := ""
	if err != nil {
		parseErr = err.Error()
		defaultKeep := config.DefaultBackupsKeep
		cfg = &config.Config{
			PollInterval: config.DefaultPollInterval,
			Debounce:     config.DefaultDebounce,
			BackupsKeep:  &defaultKeep,
			Remotes:      map[string]config.Remote{},
		}
	}

	backupsKeep := config.DefaultBackupsKeep
	if cfg.BackupsKeep != nil {
		backupsKeep = *cfg.BackupsKeep
	}

	remoteNames := make([]string, 0, len(cfg.Remotes))
	for name := range cfg.Remotes {
		remoteNames = append(remoteNames, name)
	}
	sort.Strings(remoteNames)

	remotes := make([]remoteDTO, 0, len(remoteNames))
	for _, name := range remoteNames {
		rem := cfg.Remotes[name]
		remotes = append(remotes, remoteDTO{
			Name:        name,
			URL:         rem.URL,
			Username:    rem.Username,
			Password:    rem.Password,
			InsecureTLS: rem.InsecureTLS,
		})
	}

	files := make([]fileDTO, 0, len(cfg.Files))
	for _, f := range cfg.Files {
		pi := ""
		if f.PollInterval > 0 {
			pi = f.PollInterval.String()
		}
		files = append(files, fileDTO{
			Name:         f.Name,
			Remote:       f.Remote,
			RemotePath:   f.RemotePath,
			LocalPath:    f.LocalPath,
			PollInterval: pi,
			BackupsKeep:  f.BackupsKeep,
		})
	}

	snap := m.application.Snapshot()
	cfgErr := snap.ConfigErr
	if cfgErr == "" && parseErr != "" {
		cfgErr = parseErr
	}

	asInfo, asErr := autostart.Status()
	asDTO := autostartDTO{
		Enabled: asInfo.Enabled,
		Target:  asInfo.Target,
		Detail:  asInfo.Detail,
	}
	if asErr != nil {
		asDTO.Error = asErr.Error()
	}

	writeJSON(w, http.StatusOK, configResponse{
		ConfigPath:   cfgPath,
		PollInterval: cfg.PollInterval.String(),
		Debounce:     cfg.Debounce.String(),
		BackupsKeep:  backupsKeep,
		Remotes:      remotes,
		Files:        files,
		Statuses:     mapStatuses(snap.Files),
		Autostart:    asDTO,
		ConfigError:  cfgErr,
		Paused:       snap.Paused,
	})
}

func (m *Manager) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	var req saveConfigRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Некорректный JSON: " + err.Error()})
		return
	}

	pollDur, err := parseDurationDefault(req.PollInterval, config.DefaultPollInterval)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Неверный интервал опроса (poll_interval): " + err.Error()})
		return
	}
	debounceDur, err := parseDurationDefault(req.Debounce, config.DefaultDebounce)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Неверная задержка (debounce): " + err.Error()})
		return
	}
	if req.BackupsKeep < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Количество бэкапов не может быть отрицательным"})
		return
	}

	remotes := make(map[string]config.Remote, len(req.Remotes))
	for _, rem := range req.Remotes {
		name := strings.TrimSpace(rem.Name)
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "У каждого WebDAV-сервера должно быть имя"})
			return
		}
		if _, dup := remotes[name]; dup {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("Повторяющееся имя сервера %q", name)})
			return
		}
		remotes[name] = config.Remote{
			URL:         strings.TrimSpace(rem.URL),
			Username:    strings.TrimSpace(rem.Username),
			Password:    rem.Password,
			InsecureTLS: rem.InsecureTLS,
		}
	}

	files := make([]config.FileEntry, 0, len(req.Files))
	for _, f := range req.Files {
		var fPoll time.Duration
		if strings.TrimSpace(f.PollInterval) != "" {
			d, err := time.ParseDuration(strings.TrimSpace(f.PollInterval))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("Файл %q: неверный poll_interval: %v", f.Name, err)})
				return
			}
			fPoll = d
		}
		files = append(files, config.FileEntry{
			Name:         strings.TrimSpace(f.Name),
			Remote:       strings.TrimSpace(f.Remote),
			RemotePath:   strings.TrimSpace(f.RemotePath),
			LocalPath:    strings.TrimSpace(f.LocalPath),
			PollInterval: fPoll,
			BackupsKeep:  f.BackupsKeep,
		})
	}

	keep := req.BackupsKeep
	cfg := &config.Config{
		PollInterval: pollDur,
		Debounce:     debounceDur,
		BackupsKeep:  &keep,
		Remotes:      remotes,
		Files:        files,
	}

	if err := config.Save(m.application.ConfigPath(), cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	m.logger().Info("webui: config saved", "path", m.application.ConfigPath())

	m.mu.Lock()
	pCtx := m.parentCtx
	m.mu.Unlock()
	if pCtx == nil {
		pCtx = context.Background()
	}
	m.application.ReloadNow(pCtx)

	snap := m.application.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"statuses": mapStatuses(snap.Files),
	})
}

func (m *Manager) handleTestRemote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req remoteDTO
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	cl, err := webdav.NewClient(req.URL, req.Username, req.Password, req.InsecureTLS)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	if err := cl.CheckConnection(ctx); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Подключение успешно!"})
}

func (m *Manager) handleTestFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Remote     remoteDTO `json:"remote"`
		RemotePath string    `json:"remote_path"`
		LocalPath  string    `json:"local_path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	cl, err := webdav.NewClient(req.Remote.URL, req.Remote.Username, req.Remote.Password, req.Remote.InsecureTLS)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	meta, err := cl.Stat(ctx, req.RemotePath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "NAS: " + err.Error()})
		return
	}

	remoteMsg := "NAS: не найден (будет загружен с локального)"
	if meta.Exists {
		remoteMsg = fmt.Sprintf("NAS: найден (%s)", humanBytes(meta.Size))
	}

	localMsg := "Локально: не указан"
	lp := strings.TrimSpace(req.LocalPath)
	if lp != "" {
		if strings.HasPrefix(lp, "~/") || strings.HasPrefix(lp, "~\\") {
			if home, err := os.UserHomeDir(); err == nil {
				lp = filepath.Join(home, lp[2:])
			}
		}
		if info, err := os.Stat(lp); err == nil {
			localMsg = fmt.Sprintf("Локально: найден (%s)", humanBytes(info.Size()))
		} else {
			localMsg = "Локально: пока нет (будет скачан с NAS)"
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": remoteMsg + " · " + localMsg,
	})
}

func (m *Manager) handleAutostart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	var (
		info autostart.StatusInfo
		err  error
	)
	if req.Enabled {
		info, err = autostart.Enable(m.application.ConfigPath(), m.customConfig)
	} else {
		err = autostart.Disable()
		if err == nil {
			info, err = autostart.Status()
		}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	m.logger().Info("webui: autostart updated", "enabled", info.Enabled)
	writeJSON(w, http.StatusOK, autostartDTO{
		Enabled: info.Enabled,
		Target:  info.Target,
		Detail:  info.Detail,
	})
}

func (m *Manager) handlePickFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		CurrentPath string `json:"current_path"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req)

	picked, err := open.PickFile(r.Context(), req.CurrentPath)
	if err != nil {
		if errors.Is(err, open.ErrPickerCanceled) {
			writeJSON(w, http.StatusOK, map[string]any{"canceled": true})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": picked})
}

func (m *Manager) handleSyncNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	m.mu.Lock()
	pCtx := m.parentCtx
	m.mu.Unlock()
	if pCtx == nil {
		pCtx = r.Context()
	}

	done := m.application.SyncNow(pCtx)
	select {
	case <-done:
	case <-r.Context().Done():
		writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "timeout"})
		return
	}

	snap := m.application.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"statuses": mapStatuses(snap.Files),
	})
}

func mapStatuses(in []syncer.FileStatus) []statusDTO {
	out := make([]statusDTO, 0, len(in))
	for _, s := range in {
		ts := ""
		if !s.LastSync.IsZero() {
			ts = s.LastSync.Format("15:04:05")
		}
		out = append(out, statusDTO{
			Name:         s.Name,
			LocalPath:    s.LocalPath,
			RemotePath:   s.RemotePath,
			Kind:         string(s.Kind),
			Message:      s.Message,
			LastSync:     ts,
			ConflictFile: s.ConflictFile,
		})
	}
	return out
}

func parseDurationDefault(s string, def time.Duration) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return def, nil
	}
	return time.ParseDuration(s)
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f МБ", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f КБ", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d Б", n)
	}
}

func generateToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func stripToken(raw string) string {
	if i := strings.Index(raw, "?token="); i >= 0 {
		return raw[:i]
	}
	return raw
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
