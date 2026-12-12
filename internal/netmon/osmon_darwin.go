//go:build darwin

package netmon

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

type darwinOSMonitor struct {
	fd     int
	pipeR  int
	pipeW  int
	events chan struct{}
	done   chan struct{}

	closeOnce sync.Once
}

func newOSMonitor() (osMonitor, error) {
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, 0)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	unix.CloseOnExec(p[0])
	unix.CloseOnExec(p[1])
	_ = unix.SetNonblock(p[0], true)
	_ = unix.SetNonblock(p[1], true)

	m := &darwinOSMonitor{
		fd:     fd,
		pipeR:  p[0],
		pipeW:  p[1],
		events: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go m.loop()
	return m, nil
}

func (m *darwinOSMonitor) Events() <-chan struct{} { return m.events }

func isRelevantRouteMsg(buf []byte) bool {
	// BSD routing messages begin with: uint16 msglen, uint8 version, uint8 type.
	if len(buf) < 4 {
		return false
	}
	switch buf[3] {
	case unix.RTM_NEWADDR,
		unix.RTM_DELADDR,
		unix.RTM_IFINFO,
		unix.RTM_ADD,
		unix.RTM_DELETE,
		unix.RTM_CHANGE:
		return true
	}
	return false
}

func (m *darwinOSMonitor) loop() {
	defer func() {
		_ = unix.Close(m.fd)
		_ = unix.Close(m.pipeR)
		close(m.done)
	}()

	buf := make([]byte, 4096)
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
					if isRelevantRouteMsg(buf[:n]) {
						got = true
					}
					continue
				}
				if rerr != nil {
					if errors.Is(rerr, unix.EAGAIN) || errors.Is(rerr, unix.EWOULDBLOCK) {
						break
					}
					if errors.Is(rerr, unix.EINTR) {
						continue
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

func (m *darwinOSMonitor) Close() error {
	m.closeOnce.Do(func() {
		var b [1]byte
		_, _ = unix.Write(m.pipeW, b[:])
		<-m.done
		_ = unix.Close(m.pipeW)
	})
	return nil
}
