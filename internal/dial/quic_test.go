package dial

import (
	"testing"

	"tunn.sh/internal/netwin"
)

// The caller's direct and peer-relay dials use the shared QUIC windows, so the
// caller does not throttle what the node's listener is prepared to send.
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
}
