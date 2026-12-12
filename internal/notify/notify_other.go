//go:build !windows && !linux

package notify

func Send(title, message string) {}
