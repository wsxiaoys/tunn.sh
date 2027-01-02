//go:build unix

package muxer

import (
	"context"
	"testing"
)

func TestMuxerDaemonCommandSetsid(t *testing.T) {
	cmd := muxerDaemonCommand(context.Background(), "/tmp", "hc", "server", "start")
	if cmd.Dir != "/tmp" {
		t.Fatalf("Dir = %q, want /tmp", cmd.Dir)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Fatalf("SysProcAttr.Setsid = false, want true so cold-started muxer daemons survive tunn-app restart")
	}
}
