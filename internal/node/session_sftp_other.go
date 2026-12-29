//go:build !windows

package node

import "io"

func wrapSFTPConn(rw io.ReadWriteCloser, _ string) io.ReadWriteCloser {
	return rw
}
