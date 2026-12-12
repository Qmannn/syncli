//go:build windows

package open

import (
	"os/exec"
	"path/filepath"
	"syscall"
)

func File(path string) error {
	cmd := exec.Command("cmd", "/c", "start", "", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}

func Dir(path string) error {
	dir := filepath.Dir(path)
	cmd := exec.Command("explorer", dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Start()
}
