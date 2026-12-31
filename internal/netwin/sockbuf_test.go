package netwin

import (
	"net"
	"testing"
)

func TestTuneUDPBuffersDelegates(t *testing.T) {
	t.Parallel()
	if rcv, snd := TuneUDPBuffers(nil); rcv != 0 || snd != 0 {
		t.Fatalf("TuneUDPBuffers(nil) = (%d, %d), want (0, 0)", rcv, snd)
	}
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	rcv, snd := TuneUDPBuffers(uc)
	if rcv == 0 || snd == 0 {
		t.Fatalf("TuneUDPBuffers(real) = (%d, %d), want both > 0", rcv, snd)
	}
}
