package autostart

// StatusInfo describes current OS autostart registration.
type StatusInfo struct {
	Enabled bool
	Target  string
	Detail  string
}
