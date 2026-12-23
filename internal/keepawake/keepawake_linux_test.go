//go:build linux

package keepawake

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLinuxMissingBinaryDegradesGracefully(t *testing.T) {
	prev := linuxInhibitBin
	linuxInhibitBin = filepath.Join(t.TempDir(), "no-such-systemd-inhibit")
	t.Cleanup(func() { linuxInhibitBin = prev })

	var log bytes.Buffer
	ch := make(chan State, 4)
	stop := Start(context.Background(), Config{
		Mode:     ModeAC,
		Log:      &log,
		OnChange: func(st State) { ch <- st },
	})
	defer stop()

	select {
	case st := <-ch:
		if st != StateUnavailable {
			t.Fatalf("state = %q, want %q", st, StateUnavailable)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StateUnavailable")
	}
	if !strings.Contains(log.String(), "keep-awake unavailable") {
		t.Errorf("log = %q, want unavailable message", log.String())
	}
}

func TestLinuxImmediateFailureDegradesToUnavailable(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "fake-inhibit")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	prevBin, prevSysfs, prevImm := linuxInhibitBin, linuxSysfsRoot, linuxImmediateFailWindow
	linuxInhibitBin = fakeBin
	linuxSysfsRoot = t.TempDir() // desktop (no battery)
	linuxImmediateFailWindow = 200 * time.Millisecond
	t.Cleanup(func() {
		linuxInhibitBin = prevBin
		linuxSysfsRoot = prevSysfs
		linuxImmediateFailWindow = prevImm
	})

	ch := make(chan State, 4)
	stop := Start(context.Background(), Config{
		Mode:     ModeAC,
		OnChange: func(st State) { ch <- st },
	})
	defer stop()

	select {
	case st := <-ch:
		if st != StateUnavailable {
			t.Fatalf("state = %q, want %q", st, StateUnavailable)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StateUnavailable")
	}
}

func TestLinuxACBatteryTransitions(t *testing.T) {
	dir := t.TempDir()
	sysfs := filepath.Join(dir, "power_supply")
	writeSysfsFile(t, sysfs, "AC", "type", "Mains")
	writeSysfsFile(t, sysfs, "AC", "online", "1")
	writeSysfsFile(t, sysfs, "BAT0", "type", "Battery")
	writeSysfsFile(t, sysfs, "BAT0", "status", "Charging")

	// Fake systemd-inhibit that simply runs `cat` (blocks until stdin closes).
	fakeBin := filepath.Join(dir, "fake-inhibit")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	prevBin, prevSysfs, prevPoll, prevImm := linuxInhibitBin, linuxSysfsRoot, linuxPollInterval, linuxImmediateFailWindow
	linuxInhibitBin = fakeBin
	linuxSysfsRoot = sysfs
	linuxPollInterval = 20 * time.Millisecond
	linuxImmediateFailWindow = 20 * time.Millisecond
	t.Cleanup(func() {
		linuxInhibitBin = prevBin
		linuxSysfsRoot = prevSysfs
		linuxPollInterval = prevPoll
		linuxImmediateFailWindow = prevImm
	})

	ch := make(chan State, 8)
	stop := Start(context.Background(), Config{
		Mode:     ModeAC,
		OnChange: func(st State) { ch <- st },
	})
	defer stop()

	expectState := func(want State) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("state = %q, want %q", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for state %q", want)
		}
	}

	expectState(StateActive)

	// Unplug AC -> switches to battery.
	writeSysfsFile(t, sysfs, "AC", "online", "0")
	writeSysfsFile(t, sysfs, "BAT0", "status", "Discharging")
	expectState(StateBattery)

	// Plug AC back in -> re-acquires inhibitor.
	writeSysfsFile(t, sysfs, "AC", "online", "1")
	writeSysfsFile(t, sysfs, "BAT0", "status", "Charging")
	expectState(StateActive)

	stop()
	stop()
}
