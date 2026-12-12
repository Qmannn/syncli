//go:build linux

package notify

import (
	"context"
	"os/exec"
	"time"
)

// Send displays a desktop notification via notify-send (standard on Kubuntu/KDE).
func Send(title, message string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "notify-send", "-a", "syncli", "-u", "normal", "--", title, message).Run()
	}()
}
