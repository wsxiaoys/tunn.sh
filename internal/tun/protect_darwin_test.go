//go:build darwin

package tun

import (
	"context"
	"net"
	"testing"
)

func TestInterfaceBinderDarwinSockets(t *testing.T) {
	t.Parallel()

	lo, err := net.InterfaceByName("lo0")
	if err != nil {
		t.Fatalf("InterfaceByName(lo0): %v", err)
	}

	var binder InterfaceBinder
	binder.SetInterfaceIndex(uint32(lo.Index))

	for _, network := range []string{"udp4", "udp"} {
		t.Run(network, func(t *testing.T) {
			lc := net.ListenConfig{
				Control: ProtectControl(binder.ProtectFD),
			}
			pc, err := lc.ListenPacket(context.Background(), network, ":0")
			if err != nil {
				t.Fatalf("ListenPacket(%s) with InterfaceBinder.ProtectFD(lo0=%d): %v", network, lo.Index, err)
			}
			_ = pc.Close()
		})
	}
}
