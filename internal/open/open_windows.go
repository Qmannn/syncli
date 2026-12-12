//go:build windows

package open

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

var ErrPickerCanceled = errors.New("file picker canceled")

func shellExecute(verb, file, params string) error {
	verbPtr, err := windows.UTF16PtrFromString(verb)
	if err != nil {
		return err
	}
	filePtr, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return err
	}
	var paramsPtr *uint16
	if params != "" {
		paramsPtr, err = windows.UTF16PtrFromString(params)
		if err != nil {
			return err
		}
	}
	return windows.ShellExecute(0, verbPtr, filePtr, paramsPtr, nil, windows.SW_SHOWNORMAL)
}

// File opens a file visibly with the OS default application (falls back to notepad.exe if unassociated).
func File(path string) error {
	clean := filepath.Clean(path)
	if err := shellExecute("open", clean, ""); err != nil {
		if fbErr := shellExecute("open", "notepad.exe", fmt.Sprintf(`"%s"`, clean)); fbErr != nil {
			return fmt.Errorf("open %s: %w", clean, err)
		}
	}
	return nil
}

// Dir opens Explorer visibly at the file's directory, selecting the file if it exists.
func Dir(path string) error {
	clean := filepath.Clean(path)
	if _, err := os.Stat(clean); err == nil {
		return shellExecute("open", "explorer.exe", fmt.Sprintf(`/select,"%s"`, clean))
	}
	dir := filepath.Dir(clean)
	return shellExecute("open", dir, "")
}

// URL opens a URL in the user's default browser.
func URL(rawURL string) error {
	return shellExecute("open", rawURL, "")
}

// PickFile opens a native Windows file dialog allowing selection of an existing or new file path.
func PickFile(ctx context.Context, currentPath string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	initDir := ""
	initFile := ""
	if strings.TrimSpace(currentPath) != "" {
		clean := filepath.Clean(currentPath)
		dir := filepath.Dir(clean)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			initDir = dir
		}
		initFile = filepath.Base(clean)
	}

	script := fmt.Sprintf(`
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
Add-Type -AssemblyName System.Windows.Forms
$dlg = New-Object System.Windows.Forms.SaveFileDialog
$dlg.Title = 'Выберите локальный файл для синхронизации'
$dlg.Filter = 'KeePassXC (*.kdbx)|*.kdbx|Все файлы (*.*)|*.*'
$dlg.OverwritePrompt = $false
$dlg.CheckPathExists = $true
$dlg.CreatePrompt = $false
if ('%s' -ne '') { $dlg.InitialDirectory = '%s' }
if ('%s' -ne '') { $dlg.FileName = '%s' }
$owner = New-Object System.Windows.Forms.Form
$owner.TopMost = $true
$res = $dlg.ShowDialog($owner)
$owner.Dispose()
if ($res -eq [System.Windows.Forms.DialogResult]::OK) {
    Write-Output $dlg.FileName
}
`, escapePS(initDir), escapePS(initDir), escapePS(initFile), escapePS(initFile))

	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-STA", "-WindowStyle", "Hidden", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	picked := strings.TrimSpace(out.String())
	if picked == "" {
		return "", ErrPickerCanceled
	}
	return filepath.Clean(picked), nil
}

func escapePS(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}
