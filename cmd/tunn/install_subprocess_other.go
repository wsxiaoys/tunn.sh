//go:build !windows

package main

import (
	"context"
	"os/exec"
	"time"
)

func runFetchRoomCmd(_ context.Context, cmd *exec.Cmd) error {
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}
