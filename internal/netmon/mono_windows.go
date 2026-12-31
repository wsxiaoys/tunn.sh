//go:build windows

package netmon

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL                    = windows.NewLazySystemDLL("kernel32.dll")
	procQueryUnbiasedInterruptTime = kernel32DLL.NewProc("QueryUnbiasedInterruptTime")
)

// queryUnbiasedInterruptTimeNS returns Windows' sleep-excluding monotonic clock
// in nanoseconds (100ns ticks * 100). Unlike Go's time.Now() monotonic clock on
// Windows (which reads biased KUSER_SHARED_DATA.InterruptTime and continues
// advancing during sleep/hibernate), QueryUnbiasedInterruptTime pauses while
// the host is suspended or hibernating.
//
// Package var so tests can inject deterministic sleep/wake readings.
var queryUnbiasedInterruptTimeNS = defaultQueryUnbiasedInterruptTimeNS

func defaultQueryUnbiasedInterruptTimeNS() (int64, bool) {
	if err := procQueryUnbiasedInterruptTime.Find(); err != nil {
		return 0, false
	}
	var ticks uint64
	r1, _, _ := procQueryUnbiasedInterruptTime.Call(uintptr(unsafe.Pointer(&ticks)))
	if r1 == 0 {
		return 0, false
	}
	return int64(ticks * 100), true
}

// readPlatformMono returns a sleep-excluding monotonic timestamp in nanoseconds
// when available on Windows and outside a testing/synctest bubble (where fake
// time starts at 2000-01-01T00:00:00Z).
func readPlatformMono(now time.Time) (int64, bool) {
	if now.UTC().Year() == 2000 {
		return 0, false
	}
	return queryUnbiasedInterruptTimeNS()
}
