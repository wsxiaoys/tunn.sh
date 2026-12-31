//go:build linux || darwin

package netmon

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

type unixOSMonitor struct {
	fd, pipeR, pipeW, bufSize int
	allowENOBUFS              bool
	filter                    func([]byte) bool
	pollFn                    func([]unix.PollFd, int) (int, error)
	readFn                    func(int, []byte) (int, error)
	events, done              chan struct{}
	closeOnce                 sync.Once
}

func newUnixOSMonitor(fd, pipeR, pipeW, bufSize int, allowENOBUFS bool, filter func([]byte) bool) *unixOSMonitor {
	m := &unixOSMonitor{
		fd:           fd,
		pipeR:        pipeR,
		pipeW:        pipeW,
		bufSize:      bufSize,
		allowENOBUFS: allowENOBUFS,
		filter:       filter,
		pollFn:       unix.Poll,
		readFn:       unix.Read,
		events:       make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
	go m.loop()
	return m
}

func (m *unixOSMonitor) Events() <-chan struct{} { return m.events }

func (m *unixOSMonitor) loop() {
	defer func() {
		_ = unix.Close(m.fd)
		_ = unix.Close(m.pipeR)
		close(m.events)
		close(m.done)
	}()

	buf := make([]byte, m.bufSize)
	pfds := []unix.PollFd{
		{Fd: int32(m.fd), Events: unix.POLLIN},
		{Fd: int32(m.pipeR), Events: unix.POLLIN},
	}
	for {
		pfds[0].Revents = 0
		pfds[1].Revents = 0
		if _, err := m.pollFn(pfds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if pfds[1].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			return
		}
		if pfds[0].Revents&unix.POLLNVAL != 0 {
			return
		}
		if pfds[0].Revents&(unix.POLLIN|unix.POLLERR) == 0 {
			if pfds[0].Revents&unix.POLLHUP != 0 {
				return
			}
			continue
		}
		got, progressed := false, false
		for {
			n, rerr := m.readFn(m.fd, buf)
			if n > 0 {
				progressed = true
				if m.filter == nil || m.filter(buf[:n]) {
					got = true
				}
				continue
			}
			if rerr == nil || errors.Is(rerr, unix.EAGAIN) || errors.Is(rerr, unix.EWOULDBLOCK) {
				break
			}
			if errors.Is(rerr, unix.EINTR) {
				continue
			}
			if m.allowENOBUFS && errors.Is(rerr, unix.ENOBUFS) {
				// Kernel netlink queue overflowed: still signals a change.
				progressed, got = true, true
				break
			}
			return
		}
		if got {
			select {
			case m.events <- struct{}{}:
			default:
			}
		}
		if pfds[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0 && !progressed {
			return
		}
	}
}

func (m *unixOSMonitor) Close() error {
	m.closeOnce.Do(func() {
		var b [1]byte
		_, _ = unix.Write(m.pipeW, b[:])
		<-m.done
		_ = unix.Close(m.pipeW)
	})
	return nil
}
