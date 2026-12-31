//go:build windows

package netiface

import "golang.org/x/sys/windows"

func getRawSockBufs(fd uintptr) (rcv, snd int, err error) {
	h := windows.Handle(fd)
	rcv, err = windows.GetsockoptInt(h, windows.SOL_SOCKET, windows.SO_RCVBUF)
	if err != nil {
		return 0, 0, err
	}
	snd, err = windows.GetsockoptInt(h, windows.SOL_SOCKET, windows.SO_SNDBUF)
	return rcv, snd, err
}
