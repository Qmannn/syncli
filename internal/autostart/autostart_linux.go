//go:build linux

package autostart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func desktopFilePath() (string, error) {
	cfgDir := os.Getenv("XDG_CONFIG_HOME")
	if cfgDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		cfgDir = filepath.Join(home, ".config")
	}
	return filepath.Join(cfgDir, "autostart", "syncli.desktop"), nil
}

func Enable(configPath string, customConfig bool) (StatusInfo, error) {
	exe, err := os.Executable()
	if err != nil {
		return StatusInfo{}, fmt.Errorf("resolve executable path: %w", err)
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return StatusInfo{}, err
	}

	execLine := fmt.Sprintf(`"%s"`, exe)
	if customConfig && strings.TrimSpace(configPath) != "" {
		absCfg, err := filepath.Abs(configPath)
		if err == nil {
			configPath = absCfg
		}
		execLine = fmt.Sprintf(`"%s" --config "%s"`, exe, configPath)
	}

	path, err := desktopFilePath()
	if err != nil {
		return StatusInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return StatusInfo{}, fmt.Errorf("create autostart dir: %w", err)
	}

	content := fmt.Sprintf(`[Desktop Entry]
Type=Application
Version=1.0
Name=syncli
Comment=Background WebDAV file sync for KeePassXC
Exec=%s
Terminal=false
Categories=Utility;
StartupNotify=false
X-GNOME-Autostart-enabled=true
`, execLine)

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return StatusInfo{}, fmt.Errorf("write desktop file: %w", err)
	}

	return StatusInfo{
		Enabled: true,
		Target:  execLine,
		Detail:  path,
	}, nil
}

func Disable() error {
	path, err := desktopFilePath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove desktop file: %w", err)
	}
	return nil
}

func Status() (StatusInfo, error) {
	path, err := desktopFilePath()
	if err != nil {
		return StatusInfo{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return StatusInfo{Enabled: false, Detail: path}, nil
		}
		return StatusInfo{}, err
	}

	target := ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Exec=") {
			target = strings.TrimSpace(strings.TrimPrefix(line, "Exec="))
			break
		}
	}
	return StatusInfo{
		Enabled: true,
		Target:  target,
		Detail:  path,
	}, nil
}
