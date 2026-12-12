//go:build !windows && !linux

package autostart

import "errors"

func Enable(configPath string, customConfig bool) (StatusInfo, error) {
	return StatusInfo{}, errors.New("autostart is only supported on Windows and Linux")
}

func Disable() error {
	return errors.New("autostart is only supported on Windows and Linux")
}

func Status() (StatusInfo, error) {
	return StatusInfo{}, errors.New("autostart is only supported on Windows and Linux")
}
