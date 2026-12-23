//go:build windows

package keepawake

import (
	"context"
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procSetThreadExecState   = kernel32.NewProc("SetThreadExecutionState")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")

	windowsPollInterval = 30 * time.Second
)

const (
	esContinuous     uintptr = 0x80000000
	esSystemRequired uintptr = 0x00000001
)

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

func startPlatform(ctx context.Context, cfg Config, report func(State)) func() {
	pollInterval := windowsPollInterval
	done := make(chan struct{})

	go func() {
		// SetThreadExecutionState applies to the calling OS thread.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)

		holding := false
		defer func() {
			if holding {
				_, _, _ = procSetThreadExecState.Call(esContinuous)
			}
		}()

		acquire := func() bool {
			if holding {
				return true
			}
			r1, _, err := procSetThreadExecState.Call(esContinuous | esSystemRequired)
			if r1 == 0 {
				fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake unavailable (SetThreadExecutionState: %v)\n", err)
				report(StateUnavailable)
				return false
			}
			holding = true
			report(StateActive)
			return true
		}

		release := func() {
			if !holding {
				return
			}
			_, _, _ = procSetThreadExecState.Call(esContinuous)
			holding = false
		}

		if cfg.Mode == ModeAlways {
			if !acquire() {
				return
			}
			<-ctx.Done()
			return
		}

		// ModeAC: hold while on AC or unknown/desktop; release on battery.
		syncAC := func() bool {
			if windowsOnAC() {
				return acquire()
			}
			release()
			report(StateBattery)
			return true
		}

		if !syncAC() {
			return
		}

		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !syncAC() {
					return
				}
			}
		}
	}()

	return func() { <-done }
}

func windowsOnAC() bool {
	var st systemPowerStatus
	r1, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&st)))
	if r1 == 0 {
		return true
	}
	// ACLineStatus: 0 = offline (battery), 1 = online (AC), 255 = unknown/desktop.
	return st.ACLineStatus != 0
}
