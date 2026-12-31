//go:build windows

package netmon

import (
	"errors"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	iphlpapi                         = windows.NewLazySystemDLL("iphlpapi.dll")
	procNotifyIpInterfaceChange      = iphlpapi.NewProc("NotifyIpInterfaceChange")
	procNotifyUnicastIpAddressChange = iphlpapi.NewProc("NotifyUnicastIpAddressChange")
	procNotifyRouteChange2           = iphlpapi.NewProc("NotifyRouteChange2")
	procCancelMibChangeNotify2       = iphlpapi.NewProc("CancelMibChangeNotify2")

	winCallbackOnce sync.Once
	winCallbackPtr  uintptr

	winMonMu     sync.RWMutex
	winMonNextID uintptr
	winMonitors  = map[uintptr]*winOSMonitor{}
)

// winChangeCallback is the single process-wide IP Helper callback registered
// via windows.NewCallback. PIPINTERFACE_CHANGE_CALLBACK,
// PUNICAST_IPADDRESS_CHANGE_CALLBACK, and PIPFORWARD_CHANGE_CALLBACK all share
// the same 3-argument signature (CallerContext, Row, NotificationType).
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
	addrHandle  windows.Handle
	routeHandle windows.Handle
	events      chan struct{}

	closeOnce sync.Once
}

func registerMibNotify(proc *windows.LazyProc, cb, id uintptr) (windows.Handle, error) {
	if err := proc.Find(); err != nil {
		return 0, err
	}
	var h windows.Handle
	r1, _, _ := proc.Call(
		uintptr(windows.AF_UNSPEC),
		cb,
		id,
		0, // InitialNotification = FALSE
		uintptr(unsafe.Pointer(&h)),
	)
	if r1 != 0 {
		return 0, windows.Errno(r1)
	}
	return h, nil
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
	register := func(proc *windows.LazyProc, dst *windows.Handle) {
		h, err := registerMibNotify(proc, cb, m.id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return
		}
		*dst = h
	}
	register(procNotifyIpInterfaceChange, &m.ifaceHandle)
	register(procNotifyUnicastIpAddressChange, &m.addrHandle)
	register(procNotifyRouteChange2, &m.routeHandle)

	// Degrade gracefully if at least one registration succeeded; fail only if
	// all three failed.
	if m.ifaceHandle == 0 && m.addrHandle == 0 && m.routeHandle == 0 {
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
		// handle has returned, so cancel all handles before removing m.id from
		// the dispatch map. Do not hold winMonMu across the cancel calls
		// because an in-flight callback acquires winMonMu.RLock().
		for _, hp := range []*windows.Handle{&m.ifaceHandle, &m.addrHandle, &m.routeHandle} {
			if *hp != 0 {
				if r1, _, _ := procCancelMibChangeNotify2.Call(uintptr(*hp)); r1 != 0 && firstErr == nil {
					firstErr = windows.Errno(r1)
				}
				*hp = 0
			}
		}
		winMonMu.Lock()
		delete(winMonitors, m.id)
		winMonMu.Unlock()
	})
	return firstErr
}
