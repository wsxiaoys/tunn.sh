//go:build windows

package main

import (
	"bytes"
	"context"
	"testing"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/prefs"
)

// TestWindowsDaemonSupervisorPrefsShareMode0AVLock holds a real Win32
// exclusive shareMode=0 lock on prefs.json (modeling Windows Defender / backup
// scanners) and verifies daemonSupervisor preserves self-hosted relay/port/
// shell config from its last-known-good snapshot instead of resetting to
// public "tunn.sh".
func TestWindowsDaemonSupervisorPrefsShareMode0AVLock(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("TUNN_DATA", dataDir)

	seeded := prefs.Default()
	seeded.Relay = "relay.example.internal:2222"
	seeded.PanelPort = 24444
	seeded.Node.Shell = `C:\Tools\pwsh.exe`
	seeded.Device.Enabled = true
	if err := prefs.Save(dataDir, seeded); err != nil {
		t.Fatalf("prefs.Save: %v", err)
	}

	pPtr, err := windows.UTF16PtrFromString(prefs.Path(dataDir))
	if err != nil {
		t.Fatal(err)
	}
	lockH, err := windows.CreateFile(
		pPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // exclusive lock (shareMode = 0)
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile exclusive lock on prefs.json: %v", err)
	}
	defer windows.CloseHandle(lockH)

	var panelLog bytes.Buffer
	d := &daemonSupervisor{
		ctx:          context.Background(),
		shutdownCh:   make(chan struct{}),
		panelLog:     &panelLog,
		defaultPort:  prefs.DefaultPanelPort,
		lastPrefs:    seeded,
		hasLastPrefs: true,
	}

	if got := d.effectiveRelay(); got != "relay.example.internal:2222" {
		t.Fatalf("effectiveRelay() under Win32 shareMode=0 lock = %q, want self-hosted relay", got)
	}
	if got := d.effectivePanelPort(); got != 24444 {
		t.Fatalf("effectivePanelPort() under Win32 shareMode=0 lock = %d, want 24444", got)
	}
	ncfg := d.buildNodeConfig(false, context.Background())
	if ncfg.Server != "relay.example.internal:2222" || ncfg.Shell != `C:\Tools\pwsh.exe` {
		t.Fatalf("buildNodeConfig() under Win32 shareMode=0 lock = (Server=%q, Shell=%q), want self-hosted config", ncfg.Server, ncfg.Shell)
	}
}
