//go:build linux

package netmon

import (
	"testing"
)

func TestLinuxOSMonitorOpenCloseIdempotent(t *testing.T) {
	t.Parallel()

	mon, err := newOSMonitor()
	if err != nil {
		t.Skipf("AF_NETLINK unavailable in environment: %v", err)
	}
	if mon.Events() == nil {
		t.Fatal("Events() returned nil channel")
	}
	if err := mon.Close(); err != nil {
		t.Fatalf("first Close() failed: %v", err)
	}
	if err := mon.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
}
