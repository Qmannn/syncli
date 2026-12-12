//go:build !windows

package open

import (
	"os/exec"
	"path/filepath"
	"runtime"
)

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
