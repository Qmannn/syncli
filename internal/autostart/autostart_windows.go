//go:build windows

package autostart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const (
	runKeyPath = `Software\Microsoft\Windows\CurrentVersion\Run`
	valueName  = "syncli"
)

// resolveTrayExe prefers syncliw.exe (GUI binary without console window) if present
// alongside the current executable.
func resolveTrayExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	guiExe := filepath.Join(dir, "syncliw.exe")
	if _, err := os.Stat(guiExe); err == nil {
		return guiExe, nil
	}
	return exe, nil
}

func Enable(configPath string, customConfig bool) (StatusInfo, error) {
	exe, err := resolveTrayExe()
	if err != nil {
		return StatusInfo{}, err
	}

	cmd := fmt.Sprintf(`"%s"`, exe)
	if customConfig && strings.TrimSpace(configPath) != "" {
		absCfg, err := filepath.Abs(configPath)
		if err == nil {
			configPath = absCfg
		}
		cmd = fmt.Sprintf(`"%s" --config "%s"`, exe, configPath)
	}

	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		return StatusInfo{}, fmt.Errorf("open registry Run key: %w", err)
	}
	defer k.Close()

	if err := k.SetStringValue(valueName, cmd); err != nil {
		return StatusInfo{}, fmt.Errorf("write registry value: %w", err)
	}

	return StatusInfo{
		Enabled: true,
		Target:  cmd,
		Detail:  `HKCU\` + runKeyPath + `\` + valueName,
	}, nil
}

func Disable() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open registry Run key: %w", err)
	}
	defer k.Close()

	if err := k.DeleteValue(valueName); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("delete registry value: %w", err)
	}
	return nil
}

func Status() (StatusInfo, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return StatusInfo{Enabled: false, Detail: `HKCU\` + runKeyPath}, nil
		}
		return StatusInfo{}, err
	}
	defer k.Close()

	val, _, err := k.GetStringValue(valueName)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return StatusInfo{Enabled: false, Detail: `HKCU\` + runKeyPath}, nil
		}
		return StatusInfo{}, err
	}

	return StatusInfo{
		Enabled: true,
		Target:  val,
		Detail:  `HKCU\` + runKeyPath + `\` + valueName,
	}, nil
}
