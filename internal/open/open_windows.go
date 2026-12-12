//go:build windows

package open

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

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
		// Fallback to notepad.exe if the extension has no default association.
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
