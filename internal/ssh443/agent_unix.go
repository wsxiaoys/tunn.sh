//go:build !windows

package ssh443

import (
	"context"
	"io"
	"net"
)

func dialSSHAgent(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

func defaultSSHAgentAddr() string { return "" }
