//go:build linux

package netmon

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

type linuxOSMonitor struct {
	fd     int
	pipeR  int
	pipeW  int
	events chan struct{}
	done   chan struct{}

	closeOnce sync.Once
}

func newOSMonitor() (osMonitor, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	sa := &unix.SockaddrNetlink{
		Family: unix.AF_NETLINK,
		Groups: unix.RTMGRP_LINK |
			unix.RTMGRP_IPV4_IFADDR |
			unix.RTMGRP_IPV6_IFADDR |
			unix.RTMGRP_IPV4_ROUTE |
			unix.RTMGRP_IPV6_ROUTE,
	}
	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	m := &linuxOSMonitor{
		fd:     fd,
		pipeR:  p[0],
		pipeW:  p[1],
		events: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go m.loop()
	return m, nil
}

func (m *linuxOSMonitor) Events() <-chan struct{} { return m.events }

func (m *linuxOSMonitor) loop() {
	defer func() {
		_ = unix.Close(m.fd)
		_ = unix.Close(m.pipeR)
		_ = unix.Close(m.pipeW)
		close(m.done)
	}()

	buf := make([]byte, 8192)
	pfds := []unix.PollFd{
		{Fd: int32(m.fd), Events: unix.POLLIN},
		{Fd: int32(m.pipeR), Events: unix.POLLIN},
	}
	for {
		pfds[0].Revents = 0
		pfds[1].Revents = 0
		_, err := unix.Poll(pfds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if pfds[1].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
			return
		}
		if pfds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return
		}
		if pfds[0].Revents&unix.POLLIN != 0 {
			got := false
			for {
				n, rerr := unix.Read(m.fd, buf)
				if n > 0 {
					got = true
					continue
				}
				if rerr != nil {
					if errors.Is(rerr, unix.EAGAIN) || errors.Is(rerr, unix.EWOULDBLOCK) {
						break
					}
					if errors.Is(rerr, unix.EINTR) {
						continue
					}
					if errors.Is(rerr, unix.ENOBUFS) {
						// Kernel netlink queue overflowed: still signals a change.
						got = true
						break
					}
					return
				}
				break
			}
			if got {
				select {
				case m.events <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (m *linuxOSMonitor) Close() error {
	m.closeOnce.Do(func() {
		var b [1]byte
		_, _ = unix.Write(m.pipeW, b[:])
		<-m.done
	})
	return nil
}
