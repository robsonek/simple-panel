package main

import (
	"fmt"
	"io"

	operations "github.com/robsonek/simple-panel/internal/agent"
)

// guardCommand keeps sites from what the kernel can keep them from, before any of them runs. What it does not manage is
// in the journal, and the agent finds it out again for the dashboard. It only fails if the names could not be left to
// systemd, because the unit would lose those that it has if it failed for less.
func guardCommand(args []string, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	missing, err := operations.AtBoot()
	for _, text := range missing {
		fmt.Fprintln(stderr, "simple-panel:", text)
	}
	if err != nil {
		fmt.Fprintln(stderr, "simple-panel:", err)
		return 1
	}
	return 0
}
