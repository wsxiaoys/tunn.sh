//go:build windows

package ssh443

import (
	"context"
	"io"
	"os"
)

const windowsDefaultAgentPipe = `\\.\pipe\openssh-ssh-agent`

func dialSSHAgent(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return os.OpenFile(addr, os.O_RDWR, 0)
}

func defaultSSHAgentAddr() string { return windowsDefaultAgentPipe }
