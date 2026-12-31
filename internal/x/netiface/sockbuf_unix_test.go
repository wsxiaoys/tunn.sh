//go:build !windows

package netiface

import "syscall"

func getRawSockBufs(fd uintptr) (rcv, snd int, err error) {
	rcv, err = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	if err != nil {
		return 0, 0, err
	}
	snd, err = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
	return rcv, snd, err
}
