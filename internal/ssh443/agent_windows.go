//go:build windows

package ssh443

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
)

const windowsDefaultAgentPipe = `\\.\pipe\openssh-ssh-agent`

func dialSSHAgent(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	if isWindowsNamedPipe(addr) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return os.OpenFile(strings.ReplaceAll(addr, "/", `\`), os.O_RDWR, 0)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

func defaultSSHAgentAddr() string { return windowsDefaultAgentPipe }
