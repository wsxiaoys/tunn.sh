//go:build !unix && !windows

package muxer

import "context"

func runDaemonCommand(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return muxerCommand(ctx, dir, name, args...).Output()
}
