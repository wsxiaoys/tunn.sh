//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
)

func unsupportedNodeCmd(cmd string, stderr io.Writer) int {
	fmt.Fprintf(stderr, "tunn.sh: %s is not yet supported on windows (device-only build)\n", cmd)
	return exitErr
}

func runConnect(_ []string, stderr io.Writer) int {
	return unsupportedNodeCmd("connect", stderr)
}

func runDaemon(_ []string, stderr io.Writer) int {
	return unsupportedNodeCmd("_daemon", stderr)
}

func statusCmd(_ []string, _, stderr io.Writer) int {
	return unsupportedNodeCmd("status", stderr)
}

func logsCmd(_ context.Context, _ []string, _, stderr io.Writer) int {
	return unsupportedNodeCmd("logs", stderr)
}

func disconnectCmd(_ []string, stderr io.Writer) int {
	return unsupportedNodeCmd("disconnect", stderr)
}
