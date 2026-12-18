package listener

import (
	"testing"
	"tunn.sh/internal/x/link"
)

// The node's listener and its dial-out both use the shared QUIC windows, so a
// high-BDP link is not throttled by either end.
func TestQUICConfigWindows(t *testing.T) {
	t.Parallel()
	c := quicConfig()
	if c.MaxIdleTimeout != link.QUICIdleTimeout {
		t.Errorf("MaxIdleTimeout = %s, want %s", c.MaxIdleTimeout, link.QUICIdleTimeout)
	}
	if c.KeepAlivePeriod != link.QUICKeepAlive {
		t.Errorf("KeepAlivePeriod = %s, want %s", c.KeepAlivePeriod, link.QUICKeepAlive)
	}
	if c.InitialPacketSize != link.QUICInitialPacketSize {
		t.Errorf("InitialPacketSize = %d, want %d", c.InitialPacketSize, link.QUICInitialPacketSize)
	}
	if c.DisablePathMTUDiscovery {
		t.Error("DisablePathMTUDiscovery = true, want false (PMTUD must remain enabled)")
	}
	if c.InitialStreamReceiveWindow != link.QUICStreamWindowInitial {
		t.Errorf("InitialStreamReceiveWindow = %d, want %d", c.InitialStreamReceiveWindow, link.QUICStreamWindowInitial)
	}
	if c.MaxStreamReceiveWindow != link.QUICStreamWindowMax {
		t.Errorf("MaxStreamReceiveWindow = %d, want %d", c.MaxStreamReceiveWindow, link.QUICStreamWindowMax)
	}
	if c.InitialConnectionReceiveWindow != link.QUICConnWindowInitial {
		t.Errorf("InitialConnectionReceiveWindow = %d, want %d", c.InitialConnectionReceiveWindow, link.QUICConnWindowInitial)
	}
	if c.MaxConnectionReceiveWindow != link.QUICConnWindowMax {
		t.Errorf("MaxConnectionReceiveWindow = %d, want %d", c.MaxConnectionReceiveWindow, link.QUICConnWindowMax)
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
	if l.MaxIncomingStreams != link.QUICMaxIncomingStreams {
		t.Errorf("listener MaxIncomingStreams = %d, want %d", l.MaxIncomingStreams, link.QUICMaxIncomingStreams)
	}
	if !l.EnableDatagrams {
		t.Error("listener EnableDatagrams = false, want true")
	}
	if l.MaxIncomingUniStreams != link.QUICMaxIncomingUniStreams {
		t.Errorf("listener MaxIncomingUniStreams = %d, want %d", l.MaxIncomingUniStreams, link.QUICMaxIncomingUniStreams)
	}
	if l.MaxIdleTimeout != link.QUICIdleTimeout {
		t.Errorf("listener MaxIdleTimeout = %s, want %s", l.MaxIdleTimeout, link.QUICIdleTimeout)
	}
	if l.KeepAlivePeriod != link.QUICKeepAlive {
		t.Errorf("listener KeepAlivePeriod = %s, want %s", l.KeepAlivePeriod, link.QUICKeepAlive)
	}
	if l.InitialStreamReceiveWindow != link.QUICStreamWindowInitial {
		t.Errorf("listener InitialStreamReceiveWindow = %d, want %d", l.InitialStreamReceiveWindow, link.QUICStreamWindowInitial)
	}
	if l.MaxStreamReceiveWindow != link.QUICStreamWindowMax {
		t.Errorf("listener MaxStreamReceiveWindow = %d, want %d", l.MaxStreamReceiveWindow, link.QUICStreamWindowMax)
	}
	if l.InitialConnectionReceiveWindow != link.QUICConnWindowInitial {
		t.Errorf("listener InitialConnectionReceiveWindow = %d, want %d", l.InitialConnectionReceiveWindow, link.QUICConnWindowInitial)
	}
	if l.MaxConnectionReceiveWindow != link.QUICConnWindowMax {
		t.Errorf("listener MaxConnectionReceiveWindow = %d, want %d", l.MaxConnectionReceiveWindow, link.QUICConnWindowMax)
	}
}
