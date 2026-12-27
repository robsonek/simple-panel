//go:build !linux

package agent

// guardSites is only possible on Linux.
func guardSites() error { return nil }

// HandOver is only possible on Linux.
func HandOver() error { return nil }
