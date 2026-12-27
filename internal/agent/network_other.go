//go:build !linux

package agent

import "context"

// hearRemovals is only possible on Linux.
func hearRemovals(ctx context.Context, _ func()) error {
	<-ctx.Done()
	return ctx.Err()
}
