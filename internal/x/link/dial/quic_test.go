package dial

import (
	"testing"

	"tunn.sh/internal/x/link"
)

// The caller's direct and peer-relay dials use the shared QUIC windows, so the
// caller does not throttle what the node's listener is prepared to send.
func TestDialQUICConfigWindows(t *testing.T) {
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
}
