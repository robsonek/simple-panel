//go:build !linux

package agent

import "os"

// guardSites is only possible on Linux.
func guardSites(func() guardedPeople) ([]int, error) { return nil, nil }

func lookAtNames() (nameState, error) { return nameState{}, nil }

func takeNames() ([]*os.File, error) { return nil, nil }

func handOver([]*os.File) error { return nil }
