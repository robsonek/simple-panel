//go:build !linux

package agent

// guardPorts is only possible on Linux.
func guardPorts() error { return nil }
