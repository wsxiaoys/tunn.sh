package netwin

import (
	"testing"
	"time"
)

// The flow-control windows are tunables, not design decisions: pin the exact
// values so an accidental edit is caught here rather than on a WAN link.
func TestWindowValues(t *testing.T) {
	t.Parallel()
	if QUICStreamWindowInitial != 2<<20 {
		t.Errorf("QUICStreamWindowInitial = %d, want %d", QUICStreamWindowInitial, 2<<20)
	}
	if QUICStreamWindowMax != 16<<20 {
		t.Errorf("QUICStreamWindowMax = %d, want %d", QUICStreamWindowMax, 16<<20)
	}
	if QUICConnWindowInitial != 4<<20 {
		t.Errorf("QUICConnWindowInitial = %d, want %d", QUICConnWindowInitial, 4<<20)
	}
	if QUICConnWindowMax != 32<<20 {
		t.Errorf("QUICConnWindowMax = %d, want %d", QUICConnWindowMax, 32<<20)
	}
	if SessionStreamWindow != 4<<20 {
		t.Errorf("SessionStreamWindow = %d, want %d", SessionStreamWindow, 4<<20)
	}
	if QUICIdleTimeout != 60*time.Second {
		t.Errorf("QUICIdleTimeout = %s, want 60s", QUICIdleTimeout)
	}
	if QUICKeepAlive != 25*time.Second {
		t.Errorf("QUICKeepAlive = %s, want 25s", QUICKeepAlive)
	}
	if SessionKeepAlive != 20*time.Second {
		t.Errorf("SessionKeepAlive = %s, want 20s", SessionKeepAlive)
	}
}

// Initial windows must not exceed their max, and the connection window must be
// at least as large as a single stream's, or quic-go clamps them and the
// intended sizes silently do not apply.
func TestWindowSanity(t *testing.T) {
	t.Parallel()
	if QUICStreamWindowInitial > QUICStreamWindowMax {
		t.Errorf("initial stream window %d exceeds max %d", QUICStreamWindowInitial, QUICStreamWindowMax)
	}
	if QUICConnWindowInitial > QUICConnWindowMax {
		t.Errorf("initial connection window %d exceeds max %d", QUICConnWindowInitial, QUICConnWindowMax)
	}
	if QUICConnWindowMax < QUICStreamWindowMax {
		t.Errorf("max connection window %d is smaller than max stream window %d", QUICConnWindowMax, QUICStreamWindowMax)
	}
	// Each direct or peer-relay connection carries exactly one bidi stream, so
	// the incoming cap stays small and uni streams are off.
	if QUICMaxIncomingStreams < 1 {
		t.Errorf("QUICMaxIncomingStreams = %d, want >= 1", QUICMaxIncomingStreams)
	}
	if QUICMaxIncomingUniStreams >= 0 {
		t.Errorf("QUICMaxIncomingUniStreams = %d, want negative (disabled)", QUICMaxIncomingUniStreams)
	}
}
