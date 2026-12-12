package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultPollInterval = 60 * time.Second
	DefaultDebounce     = 2 * time.Second
	DefaultBackupsKeep  = 5
)

type Config struct {
	PollInterval time.Duration     `yaml:"poll_interval"`
	Debounce     time.Duration     `yaml:"debounce"`
	BackupsKeep  *int              `yaml:"backups_keep,omitempty"`
	Remotes      map[string]Remote `yaml:"remotes"`
	Files        []FileEntry       `yaml:"files"`
}

type Remote struct {
	URL         string `yaml:"url"`
	Username    string `yaml:"username"`
	Password    string `yaml:"password"`
	InsecureTLS bool   `yaml:"insecure_tls,omitempty"`
}

type FileEntry struct {
	Name         string        `yaml:"name"`
	Remote       string        `yaml:"remote"`
	RemotePath   string        `yaml:"remote_path"`
	LocalPath    string        `yaml:"local_path"`
	PollInterval time.Duration `yaml:"poll_interval,omitempty"`
	BackupsKeep  *int          `yaml:"backups_keep,omitempty"`
}

// Key returns a stable identifier for storing per-file sync state.
func (f FileEntry) Key() string {
	rp := strings.TrimSpace(f.RemotePath)
	if !strings.HasPrefix(rp, "/") {
		rp = "/" + rp
	}
	return fmt.Sprintf("%s:%s->%s", f.Remote, rp, filepath.Clean(f.LocalPath))
}

func (c *Config) EffectivePollInterval(f FileEntry) time.Duration {
	if f.PollInterval > 0 {
		return f.PollInterval
	}
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return DefaultPollInterval
}

func (c *Config) EffectiveDebounce() time.Duration {
	if c.Debounce > 0 {
		return c.Debounce
	}
	return DefaultDebounce
}

func (c *Config) EffectiveBackupsKeep(f FileEntry) int {
	if f.BackupsKeep != nil {
		if *f.BackupsKeep < 0 {
			return 0
		}
		return *f.BackupsKeep
	}
	if c.BackupsKeep != nil {
		if *c.BackupsKeep < 0 {
			return 0
		}
		return *c.BackupsKeep
	}
	return DefaultBackupsKeep
}

func DefaultDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(base, "syncli"), nil
}

func DefaultPath() (string, error) {
	dir, err := DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.yaml"), nil
}

func StatePath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "state.json")
}

func LogPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "syncli.log")
}

func BackupDir(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "backups")
}

func LockPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "syncli.lock")
}

func Load(path string) (*Config, error) {
	cfg, err := LoadRaw(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadRaw reads and normalizes config.yaml without running Validate (useful for settings UI recovery).
func LoadRaw(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml %s: %w", path, err)
	}

	if cfg.PollInterval == 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.Debounce == 0 {
		cfg.Debounce = DefaultDebounce
	}
	if cfg.Remotes == nil {
		cfg.Remotes = make(map[string]Remote)
	}

	for i := range cfg.Files {
		expanded, err := expandHome(cfg.Files[i].LocalPath)
		if err != nil {
			return nil, fmt.Errorf("file %q local_path: %w", cfg.Files[i].Name, err)
		}
		if expanded != "" {
			abs, err := filepath.Abs(expanded)
			if err == nil {
				expanded = abs
			}
		}
		cfg.Files[i].LocalPath = filepath.Clean(expanded)
		if cfg.Files[i].Name == "" && cfg.Files[i].LocalPath != "" {
			cfg.Files[i].Name = filepath.Base(cfg.Files[i].LocalPath)
		}
	}

	return &cfg, nil
}

// Save validates cfg and atomically writes it to path in standard config.yaml format.
func Save(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("config is nil")
	}

	// Normalize a shallow copy for validation while preserving user-provided local_path formatting where valid.
	cp := *cfg
	if cp.PollInterval == 0 {
		cp.PollInterval = DefaultPollInterval
	}
	if cp.Debounce == 0 {
		cp.Debounce = DefaultDebounce
	}
	cp.Files = make([]FileEntry, len(cfg.Files))
	copy(cp.Files, cfg.Files)
	for i := range cp.Files {
		cp.Files[i].Name = strings.TrimSpace(cp.Files[i].Name)
		cp.Files[i].Remote = strings.TrimSpace(cp.Files[i].Remote)
		cp.Files[i].RemotePath = strings.TrimSpace(cp.Files[i].RemotePath)
		cp.Files[i].LocalPath = strings.TrimSpace(cp.Files[i].LocalPath)
		if cp.Files[i].LocalPath != "" {
			if expanded, err := expandHome(cp.Files[i].LocalPath); err == nil && expanded != "" {
				if abs, err := filepath.Abs(expanded); err == nil {
					cp.Files[i].LocalPath = filepath.Clean(abs)
				}
			}
		}
		if cp.Files[i].Name == "" && cp.Files[i].LocalPath != "" {
			cp.Files[i].Name = filepath.Base(cp.Files[i].LocalPath)
		}
	}

	if err := cp.Validate(); err != nil {
		return err
	}

	// Write original trimmed user paths (so e.g. ~/Sync/... stays readable if desired) with normalized defaults.
	toWrite := *cfg
	toWrite.PollInterval = cp.PollInterval
	toWrite.Debounce = cp.Debounce
	toWrite.Files = make([]FileEntry, len(cfg.Files))
	for i, f := range cfg.Files {
		f.Name = cp.Files[i].Name
		f.Remote = cp.Files[i].Remote
		f.RemotePath = cp.Files[i].RemotePath
		f.LocalPath = strings.TrimSpace(f.LocalPath)
		toWrite.Files[i] = f
	}

	body, err := yaml.Marshal(&toWrite)
	if err != nil {
		return fmt.Errorf("marshal config yaml: %w", err)
	}

	header := "# Конфигурация syncli\n# Можно редактировать вручную или через веб-интерфейс «Настройки» в трее.\n\n"
	content := append([]byte(header), body...)

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, 0o600); err != nil {
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace config %s: %w", path, err)
	}
	return nil
}

func (c *Config) Validate() error {
	if c.PollInterval < 5*time.Second {
		return errors.New("poll_interval must be at least 5s")
	}
	if c.Debounce < 200*time.Millisecond {
		return errors.New("debounce must be at least 200ms")
	}
	if len(c.Remotes) == 0 {
		return errors.New("at least one remote must be configured")
	}
	for name, r := range c.Remotes {
		if strings.TrimSpace(r.URL) == "" {
			return fmt.Errorf("remote %q: url is required", name)
		}
		u, err := url.Parse(r.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("remote %q: invalid url %q (expected http:// or https://)", name, r.URL)
		}
	}
	if len(c.Files) == 0 {
		return errors.New("at least one file entry must be configured")
	}

	seenLocal := make(map[string]string, len(c.Files))
	for i, f := range c.Files {
		label := f.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if _, ok := c.Remotes[f.Remote]; !ok {
			return fmt.Errorf("file %q: unknown remote %q", label, f.Remote)
		}
		if strings.TrimSpace(f.RemotePath) == "" {
			return fmt.Errorf("file %q: remote_path is required", label)
		}
		if strings.TrimSpace(f.LocalPath) == "" || f.LocalPath == "." {
			return fmt.Errorf("file %q: local_path is required", label)
		}
		if f.PollInterval != 0 && f.PollInterval < 5*time.Second {
			return fmt.Errorf("file %q: poll_interval must be at least 5s", label)
		}
		norm := strings.ToLower(filepath.Clean(f.LocalPath))
		if prev, dup := seenLocal[norm]; dup {
			return fmt.Errorf("file %q duplicates local_path of %q (%s)", label, prev, f.LocalPath)
		}
		seenLocal[norm] = label
	}
	return nil
}

func expandHome(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

const configTemplate = `# Конфигурация syncli
# После редактирования сохраните файл — syncli подхватит изменения автоматически.

poll_interval: 60s        # интервал опроса WebDAV-сервера
debounce: 2s              # задержка после локального сохранения (для safe-save KeePassXC)
backups_keep: 5           # сколько локальных бэкапов хранить перед перезаписью (0 = выключить)

remotes:
  nas:
    url: "https://my-nas.synology.me:5006"
    username: "webdav-user"
    password: "change-me"
    insecure_tls: false   # поставьте true только для самоподписанного сертификата

files:
  - name: "KeePass"
    remote: "nas"
    remote_path: "/keepass/passwords.kdbx"
    local_path: "~/Sync/passwords.kdbx"
`

func WriteTemplate(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("config already exists at %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(configTemplate), 0o600); err != nil {
		return fmt.Errorf("write template config: %w", err)
	}
	return nil
}
