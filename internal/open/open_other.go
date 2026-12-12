//go:build !windows

package open

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var ErrPickerCanceled = errors.New("file picker canceled")

func File(path string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", path).Start()
	}
	return exec.Command("xdg-open", path).Start()
}

func Dir(path string) error {
	dir := filepath.Dir(path)
	if runtime.GOOS == "darwin" {
		return exec.Command("open", dir).Start()
	}
	return exec.Command("xdg-open", dir).Start()
}

func URL(rawURL string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", rawURL).Start()
	}
	return exec.Command("xdg-open", rawURL).Start()
}

// PickFile opens a native file dialog via kdialog (KDE/Kubuntu) or zenity.
func PickFile(ctx context.Context, currentPath string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	startPath := strings.TrimSpace(currentPath)
	if startPath == "" {
		startPath = "."
	}

	if kdialog, err := exec.LookPath("kdialog"); err == nil {
		cmd := exec.CommandContext(ctx, kdialog,
			"--title", "Выберите локальный файл для синхронизации",
			"--getsavefilename", startPath,
			"*.kdbx|KeePassXC (*.kdbx)\n*|Все файлы (*)",
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return "", ErrPickerCanceled
		}
		picked := strings.TrimSpace(out.String())
		if picked == "" {
			return "", ErrPickerCanceled
		}
		return filepath.Clean(picked), nil
	}

	if zenity, err := exec.LookPath("zenity"); err == nil {
		cmd := exec.CommandContext(ctx, zenity,
			"--file-selection",
			"--save",
			"--title=Выберите локальный файл для синхронизации",
			"--filename="+startPath,
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return "", ErrPickerCanceled
		}
		picked := strings.TrimSpace(out.String())
		if picked == "" {
			return "", ErrPickerCanceled
		}
		return filepath.Clean(picked), nil
	}

	return "", errors.New("kdialog или zenity не найдены — введите путь вручную")
}
