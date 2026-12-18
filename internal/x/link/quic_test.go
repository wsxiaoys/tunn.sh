package link

import (
	"testing"
	"time"
)

func TestQUICWindowValues(t *testing.T) {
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
	if QUICIdleTimeout != 60*time.Second {
		t.Errorf("QUICIdleTimeout = %s, want 60s", QUICIdleTimeout)
	}
	if QUICKeepAlive != 25*time.Second {
		t.Errorf("QUICKeepAlive = %s, want 25s", QUICKeepAlive)
	}
	if QUICStreamWindowInitial > QUICStreamWindowMax {
		t.Errorf("initial stream window %d exceeds max %d", QUICStreamWindowInitial, QUICStreamWindowMax)
	}
	if QUICConnWindowInitial > QUICConnWindowMax {
		t.Errorf("initial connection window %d exceeds max %d", QUICConnWindowInitial, QUICConnWindowMax)
	}
	if QUICConnWindowMax < QUICStreamWindowMax {
		t.Errorf("max connection window %d is smaller than max stream window %d", QUICConnWindowMax, QUICStreamWindowMax)
	}
	if QUICMaxIncomingStreams != 513 {
		t.Errorf("QUICMaxIncomingStreams = %d, want 513", QUICMaxIncomingStreams)
	}
	if QUICMaxIncomingUniStreams >= 0 {
		t.Errorf("QUICMaxIncomingUniStreams = %d, want negative (disabled)", QUICMaxIncomingUniStreams)
	}
}
