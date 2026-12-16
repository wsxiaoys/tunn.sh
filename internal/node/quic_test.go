package node

import (
	"testing"

	"tunn.sh/internal/netwin"
)

// The node's listener and its dial-out both use the shared QUIC windows, so a
// high-BDP link is not throttled by either end.
func TestQUICConfigWindows(t *testing.T) {
	t.Parallel()
	c := quicConfig()
	if c.MaxIdleTimeout != netwin.QUICIdleTimeout {
		t.Errorf("MaxIdleTimeout = %s, want %s", c.MaxIdleTimeout, netwin.QUICIdleTimeout)
	}
	if c.KeepAlivePeriod != netwin.QUICKeepAlive {
		t.Errorf("KeepAlivePeriod = %s, want %s", c.KeepAlivePeriod, netwin.QUICKeepAlive)
	}
	if c.InitialPacketSize != netwin.QUICInitialPacketSize {
		t.Errorf("InitialPacketSize = %d, want %d", c.InitialPacketSize, netwin.QUICInitialPacketSize)
	}
	if c.DisablePathMTUDiscovery {
		t.Error("DisablePathMTUDiscovery = true, want false (PMTUD must remain enabled)")
	}
	if c.InitialStreamReceiveWindow != netwin.QUICStreamWindowInitial {
		t.Errorf("InitialStreamReceiveWindow = %d, want %d", c.InitialStreamReceiveWindow, netwin.QUICStreamWindowInitial)
	}
	if c.MaxStreamReceiveWindow != netwin.QUICStreamWindowMax {
		t.Errorf("MaxStreamReceiveWindow = %d, want %d", c.MaxStreamReceiveWindow, netwin.QUICStreamWindowMax)
	}
	if c.InitialConnectionReceiveWindow != netwin.QUICConnWindowInitial {
		t.Errorf("InitialConnectionReceiveWindow = %d, want %d", c.InitialConnectionReceiveWindow, netwin.QUICConnWindowInitial)
	}
	if c.MaxConnectionReceiveWindow != netwin.QUICConnWindowMax {
		t.Errorf("MaxConnectionReceiveWindow = %d, want %d", c.MaxConnectionReceiveWindow, netwin.QUICConnWindowMax)
	}
	if !c.EnableDatagrams {
		t.Error("EnableDatagrams = false, want true")
	}
	// The bare config must leave the incoming-stream caps at quic-go's default
	// (0) so a dialer does not impose them on the node.
	if c.MaxIncomingStreams != 0 || c.MaxIncomingUniStreams != 0 {
		t.Errorf("quicConfig set incoming caps: streams=%d uni=%d, want 0/0", c.MaxIncomingStreams, c.MaxIncomingUniStreams)
	}
}

// The node's QUIC listener caps incoming streams: each direct or peer-relay
// connection opens exactly one bidi stream, so anything past the cap is a
// flood, and unidirectional streams are disabled. It otherwise mirrors the
// dialer's windows.
func TestQUICListenerConfigCaps(t *testing.T) {
	t.Parallel()
	l := quicListenerConfig()
	if l.MaxIncomingStreams != netwin.QUICMaxIncomingStreams {
		t.Errorf("listener MaxIncomingStreams = %d, want %d", l.MaxIncomingStreams, netwin.QUICMaxIncomingStreams)
	}
	if !l.EnableDatagrams {
		t.Error("listener EnableDatagrams = false, want true")
	}
	if l.MaxIncomingUniStreams != netwin.QUICMaxIncomingUniStreams {
		t.Errorf("listener MaxIncomingUniStreams = %d, want %d", l.MaxIncomingUniStreams, netwin.QUICMaxIncomingUniStreams)
	}
	if l.MaxIdleTimeout != netwin.QUICIdleTimeout {
		t.Errorf("listener MaxIdleTimeout = %s, want %s", l.MaxIdleTimeout, netwin.QUICIdleTimeout)
	}
	if l.KeepAlivePeriod != netwin.QUICKeepAlive {
		t.Errorf("listener KeepAlivePeriod = %s, want %s", l.KeepAlivePeriod, netwin.QUICKeepAlive)
	}
	if l.InitialStreamReceiveWindow != netwin.QUICStreamWindowInitial {
		t.Errorf("listener InitialStreamReceiveWindow = %d, want %d", l.InitialStreamReceiveWindow, netwin.QUICStreamWindowInitial)
	}
	if l.MaxStreamReceiveWindow != netwin.QUICStreamWindowMax {
		t.Errorf("listener MaxStreamReceiveWindow = %d, want %d", l.MaxStreamReceiveWindow, netwin.QUICStreamWindowMax)
	}
	if l.InitialConnectionReceiveWindow != netwin.QUICConnWindowInitial {
		t.Errorf("listener InitialConnectionReceiveWindow = %d, want %d", l.InitialConnectionReceiveWindow, netwin.QUICConnWindowInitial)
	}
	if l.MaxConnectionReceiveWindow != netwin.QUICConnWindowMax {
		t.Errorf("listener MaxConnectionReceiveWindow = %d, want %d", l.MaxConnectionReceiveWindow, netwin.QUICConnWindowMax)
	}
}
