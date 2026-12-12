//go:build windows

package netmon

import (
	"errors"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                    = windows.NewLazySystemDLL("iphlpapi.dll")
	procNotifyIpInterfaceChange = iphlpapi.NewProc("NotifyIpInterfaceChange")
	procNotifyRouteChange2      = iphlpapi.NewProc("NotifyRouteChange2")
	procCancelMibChangeNotify2  = iphlpapi.NewProc("CancelMibChangeNotify2")

	winCallbackOnce sync.Once
	winCallbackPtr  uintptr

	winMonMu     sync.RWMutex
	winMonNextID uintptr
	winMonitors  = map[uintptr]*winOSMonitor{}
)

// winChangeCallback is the single process-wide IP Helper callback registered
// via windows.NewCallback. Both PIPINTERFACE_CHANGE_CALLBACK and
// PIPFORWARD_CHANGE_CALLBACK share the same 3-argument signature
// (CallerContext, Row, NotificationType).
func winChangeCallback(callerContext, _, _ uintptr) uintptr {
	winMonMu.RLock()
	m := winMonitors[callerContext]
	winMonMu.RUnlock()
	if m != nil {
		m.signal()
	}
	return 0
}

func getWinChangeCallback() uintptr {
	winCallbackOnce.Do(func() {
		winCallbackPtr = windows.NewCallback(winChangeCallback)
	})
	return winCallbackPtr
}

type winOSMonitor struct {
	id          uintptr
	ifaceHandle windows.Handle
	routeHandle windows.Handle
	events      chan struct{}

	closeOnce sync.Once
}

func newOSMonitor() (osMonitor, error) {
	if err := procCancelMibChangeNotify2.Find(); err != nil {
		return nil, err
	}

	m := &winOSMonitor{
		events: make(chan struct{}, 1),
	}

	winMonMu.Lock()
	winMonNextID++
	if winMonNextID == 0 {
		winMonNextID = 1
	}
	m.id = winMonNextID
	winMonitors[m.id] = m
	winMonMu.Unlock()

	cb := getWinChangeCallback()

	var firstErr error
	if err := procNotifyIpInterfaceChange.Find(); err == nil {
		var h windows.Handle
		r1, _, _ := procNotifyIpInterfaceChange.Call(
			uintptr(windows.AF_UNSPEC),
			cb,
			m.id,
			0, // InitialNotification = FALSE
			uintptr(unsafe.Pointer(&h)),
		)
		if r1 == 0 && h != 0 {
			m.ifaceHandle = h
		} else if r1 != 0 && firstErr == nil {
			firstErr = windows.Errno(r1)
		}
	} else {
		firstErr = err
	}

	if err := procNotifyRouteChange2.Find(); err == nil {
		var h windows.Handle
		r1, _, _ := procNotifyRouteChange2.Call(
			uintptr(windows.AF_UNSPEC),
			cb,
			m.id,
			0, // InitialNotification = FALSE
			uintptr(unsafe.Pointer(&h)),
		)
		if r1 == 0 && h != 0 {
			m.routeHandle = h
		} else if r1 != 0 && firstErr == nil {
			firstErr = windows.Errno(r1)
		}
	} else if firstErr == nil {
		firstErr = err
	}

	// Degrade gracefully if at least one registration succeeded; fail only if
	// both failed.
	if m.ifaceHandle == 0 && m.routeHandle == 0 {
		winMonMu.Lock()
		delete(winMonitors, m.id)
		winMonMu.Unlock()
		if firstErr == nil {
			firstErr = errors.New("windows network change notification registration failed")
		}
		return nil, firstErr
	}

	return m, nil
}

func (m *winOSMonitor) Events() <-chan struct{} { return m.events }

func (m *winOSMonitor) signal() {
	select {
	case m.events <- struct{}{}:
	default:
	}
}

func (m *winOSMonitor) Close() error {
	var firstErr error
	m.closeOnce.Do(func() {
		// CancelMibChangeNotify2 blocks until any in-flight callback for the
		// handle has returned, so cancel both handles before removing m.id
		// from the dispatch map. Do not hold winMonMu across the cancel calls
		// because an in-flight callback acquires winMonMu.RLock().
		if m.ifaceHandle != 0 {
			if r1, _, _ := procCancelMibChangeNotify2.Call(uintptr(m.ifaceHandle)); r1 != 0 && firstErr == nil {
				firstErr = windows.Errno(r1)
			}
			m.ifaceHandle = 0
		}
		if m.routeHandle != 0 {
			if r1, _, _ := procCancelMibChangeNotify2.Call(uintptr(m.routeHandle)); r1 != 0 && firstErr == nil {
				firstErr = windows.Errno(r1)
			}
			m.routeHandle = 0
		}
		winMonMu.Lock()
		delete(winMonitors, m.id)
		winMonMu.Unlock()
	})
	return firstErr
}
