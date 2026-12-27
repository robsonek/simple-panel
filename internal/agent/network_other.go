//go:build !linux

package agent

import "context"

// hearNetwork is only possible on Linux.
func hearNetwork(ctx context.Context, _ func()) error {
	<-ctx.Done()
	return ctx.Err()
}
