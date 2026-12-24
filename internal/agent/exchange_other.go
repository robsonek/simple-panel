//go:build !linux

package agent

import "os"

// exchangePaths is for the tests on other systems. It takes three steps.
func exchangePaths(one, other string) error {
	parked := one + ".parked"
	if err := os.Rename(one, parked); err != nil {
		return err
	}
	if err := os.Rename(other, one); err != nil {
		return err
	}
	return os.Rename(parked, other)
}
