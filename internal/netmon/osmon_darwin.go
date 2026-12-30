//go:build darwin

package netmon

import "golang.org/x/sys/unix"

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
	return newUnixOSMonitor(fd, p[0], p[1], 4096, false, isRelevantRouteMsg), nil
}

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
