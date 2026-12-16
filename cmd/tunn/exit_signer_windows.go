//go:build windows

package main

import (
	"context"
	"io"
	"os"
)

func dialSSHAgent(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return os.OpenFile(addr, os.O_RDWR, 0)
}
