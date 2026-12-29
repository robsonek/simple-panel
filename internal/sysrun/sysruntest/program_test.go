package sysruntest

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
)

// Many write their programs and start them at the same time. With os.WriteFile, some starts fail on Linux.
func TestAProgramCanBeStartedAtOnce(t *testing.T) {
	dir := t.TempDir()
	var all sync.WaitGroup
	for i := range 16 {
		all.Go(func() {
			for n := range 40 {
				path := filepath.Join(dir, fmt.Sprintf("%d-%d", i, n))
				if err := WriteProgram(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Error(err)
					return
				}
				if _, err := (sysrun.Exec{}).Run(t.Context(), sysrun.Cmd{Path: path}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	all.Wait()
}
