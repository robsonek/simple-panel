//go:build !linux

package notify

// OnlyPorts is for the server, which has Linux.
func OnlyPorts(...int) error { return nil }
