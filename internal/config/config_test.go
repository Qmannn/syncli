package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadValidAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `
remotes:
  nas:
    url: "https://nas.example.com:5006"
    username: "u"
    password: "p"
files:
  - name: "KeePass"
    remote: "nas"
    remote_path: "/keepass/db.kdbx"
    local_path: "` + filepath.ToSlash(filepath.Join(dir, "db.kdbx")) + `"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.PollInterval != DefaultPollInterval {
		t.Fatalf("expected default poll_interval %v, got %v", DefaultPollInterval, cfg.PollInterval)
	}
	if cfg.Debounce != DefaultDebounce {
		t.Fatalf("expected default debounce %v, got %v", DefaultDebounce, cfg.Debounce)
	}
	if got := cfg.EffectiveBackupsKeep(cfg.Files[0]); got != DefaultBackupsKeep {
		t.Fatalf("expected default backups_keep %d, got %d", DefaultBackupsKeep, got)
	}
}

func TestBackupsKeepZeroAllowed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `
backups_keep: 0
poll_interval: 10s
debounce: 500ms
remotes:
  nas:
    url: "https://nas.example.com:5006"
files:
  - remote: "nas"
    remote_path: "/db.kdbx"
    local_path: "` + filepath.ToSlash(filepath.Join(dir, "db.kdbx")) + `"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if got := cfg.EffectiveBackupsKeep(cfg.Files[0]); got != 0 {
		t.Fatalf("expected backups_keep 0, got %d", got)
	}
	if cfg.PollInterval != 10*time.Second {
		t.Fatalf("expected 10s poll_interval, got %v", cfg.PollInterval)
	}
	if cfg.Files[0].Name != "db.kdbx" {
		t.Fatalf("expected fallback file name db.kdbx, got %q", cfg.Files[0].Name)
	}
}

func TestValidateErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "unknown remote",
			yaml: `
remotes:
  nas: { url: "https://nas.example.com" }
files:
  - remote: "other"
    remote_path: "/a"
    local_path: "/tmp/a"
`,
		},
		{
			name: "invalid url",
			yaml: `
remotes:
  nas: { url: "ftp://nas.example.com" }
files:
  - remote: "nas"
    remote_path: "/a"
    local_path: "/tmp/a"
`,
		},
		{
			name: "duplicate local path",
			yaml: `
remotes:
  nas: { url: "https://nas.example.com" }
files:
  - name: "A"
    remote: "nas"
    remote_path: "/a"
    local_path: "` + filepath.ToSlash(filepath.Join(dir, "same.kdbx")) + `"
  - name: "B"
    remote: "nas"
    remote_path: "/b"
    local_path: "` + filepath.ToSlash(filepath.Join(dir, "same.kdbx")) + `"
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(p); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestWriteTemplateDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "config.yaml")
	if err := WriteTemplate(p); err != nil {
		t.Fatalf("first WriteTemplate failed: %v", err)
	}
	if err := WriteTemplate(p); err == nil {
		t.Fatalf("expected second WriteTemplate to fail")
	}
}
