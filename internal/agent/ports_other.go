//go:build !linux

package agent

import "os"

// guardSites is only possible on Linux.
func guardSites(func() []int) (sparedPeople, error) { return sparedPeople{}, nil }

func lookAtNames() (nameState, error) { return nameState{}, nil }

func takeNames() ([]*os.File, error) { return nil, nil }

func handOver([]*os.File) error { return nil }
