//go:build windows

package node

import "io"

func wrapSFTPConn(rw io.ReadWriteCloser, home string) io.ReadWriteCloser {
	return newWinSFTPConn(rw, home)
}
