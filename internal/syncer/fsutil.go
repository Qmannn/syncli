package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// FileSHA256 computes the SHA-256 hex digest and size of path, with retries
// for transient file locks (common during KeePassXC safe-save on Windows).
func FileSHA256(path string) (string, int64, error) {
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			time.Sleep(150 * time.Millisecond)
		}
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", 0, err
			}
			lastErr = err
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		closeErr := f.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if closeErr != nil {
			lastErr = closeErr
			continue
		}
		return hex.EncodeToString(h.Sum(nil)), n, nil
	}
	return "", 0, fmt.Errorf("hash %s: %w", path, lastErr)
}

// AtomicReplace moves tmpPath over targetPath with retries for brief Windows locks.
func AtomicReplace(tmpPath, targetPath string) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("create target dir: %w", err)
	}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if err := os.Rename(tmpPath, targetPath); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return fmt.Errorf("replace %s: %w", targetPath, lastErr)
}

// CreateBackup copies localPath into backupDir/<sanitizedName>/ and prunes older copies beyond keep.
func CreateBackup(localPath, backupDir, entryName string, keep int, now time.Time) error {
	if keep <= 0 {
		return nil
	}
	if _, err := os.Stat(localPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	subDir := filepath.Join(backupDir, sanitizePathPart(entryName))
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}

	base := filepath.Base(localPath)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	backupName := fmt.Sprintf("%s.%s%s", stem, now.Format("20060102-150405.000"), ext)
	dstPath := filepath.Join(subDir, backupName)

	if err := copyFile(localPath, dstPath); err != nil {
		return fmt.Errorf("copy backup: %w", err)
	}

	entries, err := os.ReadDir(subDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > keep {
		_ = os.Remove(filepath.Join(subDir, names[0]))
		names = names[1:]
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// ConflictPath builds a sibling conflict filename next to localPath.
func ConflictPath(localPath string, now time.Time) string {
	ext := filepath.Ext(localPath)
	stem := strings.TrimSuffix(localPath, ext)
	return fmt.Sprintf("%s.conflict-%s%s", stem, now.Format("20060102-150405"), ext)
}

func sanitizePathPart(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	res := strings.Trim(b.String(), "._")
	if res == "" {
		return "default"
	}
	return res
}

func createTempNear(targetPath string) (*os.File, string, error) {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", fmt.Errorf("create dir %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".syncli-*.tmp")
	if err != nil {
		return nil, "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	return f, f.Name(), nil
}
