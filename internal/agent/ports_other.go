//go:build !linux

package agent

// guardSites is only possible on Linux.
func guardSites() error { return nil }
