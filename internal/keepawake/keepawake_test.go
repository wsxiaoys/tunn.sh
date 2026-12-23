package keepawake

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStartModeOff(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		states []State
	)
	stop := Start(context.Background(), Config{
		Mode: ModeOff,
		OnChange: func(st State) {
			mu.Lock()
			states = append(states, st)
			mu.Unlock()
		},
	})
	// stop must be safe to call multiple times.
	stop()
	stop()

	mu.Lock()
	defer mu.Unlock()
	if len(states) != 1 || states[0] != StateOff {
		t.Fatalf("states = %v, want [%s]", states, StateOff)
	}
}

func TestNormalizeMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   Mode
		want Mode
	}{
		{"", ModeAC},
		{ModeAC, ModeAC},
		{ModeAlways, ModeAlways},
		{ModeOff, ModeOff},
		{Mode("unknown"), ModeAC},
	}
	for _, tc := range cases {
		if got := normalizeMode(tc.in); got != tc.want {
			t.Errorf("normalizeMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func writeSysfsFile(t *testing.T, root, dev, name, val string) {
	t.Helper()
	dir := filepath.Join(root, dev)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(val+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadLinuxPowerSupply(t *testing.T) {
	t.Parallel()

	t.Run("missing sysfs treated as desktop AC", func(t *testing.T) {
		t.Parallel()
		hasBat, onAC := readLinuxPowerSupply(filepath.Join(t.TempDir(), "missing"))
		if hasBat || !onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (false, true)", hasBat, onAC)
		}
	})

	t.Run("empty sysfs treated as desktop AC", func(t *testing.T) {
		t.Parallel()
		hasBat, onAC := readLinuxPowerSupply(t.TempDir())
		if hasBat || !onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (false, true)", hasBat, onAC)
		}
	})

	t.Run("desktop with Mains only", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeSysfsFile(t, root, "AC0", "type", "Mains")
		writeSysfsFile(t, root, "AC0", "online", "1")
		hasBat, onAC := readLinuxPowerSupply(root)
		if hasBat || !onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (false, true)", hasBat, onAC)
		}
	})

	t.Run("laptop on AC", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeSysfsFile(t, root, "AC", "type", "Mains")
		writeSysfsFile(t, root, "AC", "online", "1")
		writeSysfsFile(t, root, "BAT0", "type", "Battery")
		writeSysfsFile(t, root, "BAT0", "status", "Charging")
		hasBat, onAC := readLinuxPowerSupply(root)
		if !hasBat || !onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (true, true)", hasBat, onAC)
		}
	})

	t.Run("laptop on battery", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeSysfsFile(t, root, "AC", "type", "Mains")
		writeSysfsFile(t, root, "AC", "online", "0")
		writeSysfsFile(t, root, "BAT0", "type", "Battery")
		writeSysfsFile(t, root, "BAT0", "status", "Discharging")
		hasBat, onAC := readLinuxPowerSupply(root)
		if !hasBat || onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (true, false)", hasBat, onAC)
		}
	})

	t.Run("laptop on USB-PD", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeSysfsFile(t, root, "ucsi-source-psy", "type", "USB_PD")
		writeSysfsFile(t, root, "ucsi-source-psy", "online", "1")
		writeSysfsFile(t, root, "BAT0", "type", "Battery")
		writeSysfsFile(t, root, "BAT0", "status", "Not charging")
		hasBat, onAC := readLinuxPowerSupply(root)
		if !hasBat || !onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (true, true)", hasBat, onAC)
		}
	})

	t.Run("battery only without Mains entry uses status", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeSysfsFile(t, root, "BAT0", "type", "Battery")
		writeSysfsFile(t, root, "BAT0", "status", "Charging")
		hasBat, onAC := readLinuxPowerSupply(root)
		if !hasBat || !onAC {
			t.Fatalf("charging: got (hasBat=%v, onAC=%v), want (true, true)", hasBat, onAC)
		}
		writeSysfsFile(t, root, "BAT0", "status", "Discharging")
		hasBat, onAC = readLinuxPowerSupply(root)
		if !hasBat || onAC {
			t.Fatalf("discharging: got (hasBat=%v, onAC=%v), want (true, false)", hasBat, onAC)
		}
	})

	t.Run("desktop with peripheral Device battery ignored", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeSysfsFile(t, root, "hidpp_battery_0", "type", "Battery")
		writeSysfsFile(t, root, "hidpp_battery_0", "scope", "Device")
		writeSysfsFile(t, root, "hidpp_battery_0", "status", "Discharging")
		hasBat, onAC := readLinuxPowerSupply(root)
		if hasBat || !onAC {
			t.Fatalf("got (hasBat=%v, onAC=%v), want (false, true)", hasBat, onAC)
		}
	})
}
