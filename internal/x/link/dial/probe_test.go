package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
)

func TestBetterRaceErrorRanking(t *testing.T) {
	t.Parallel()
	cancelErr := &dialPhaseError{phase: phaseCanceled, err: context.Canceled}
	connTimeout := &dialPhaseError{phase: phaseConnect, relay: true, detail: "via R", timeout: true, err: context.DeadlineExceeded}
	connRefuse := &dialPhaseError{phase: phaseConnect, relay: true, detail: "via R", err: errors.New("tls: alert")}
	pairTimeout := &dialPhaseError{phase: phasePair, relay: true, detail: "via R", timeout: true, err: context.DeadlineExceeded}
	pairRefuse := &dialPhaseError{phase: phasePair, relay: true, detail: "via R", err: io.EOF}
	diagTimeout := &dialPhaseError{phase: phaseDiag, relay: true, detail: "via R", timeout: true, err: context.DeadlineExceeded}

	ordered := []error{cancelErr, connTimeout, connRefuse, pairTimeout, pairRefuse, diagTimeout}
	for i := 0; i < len(ordered); i++ {
		for j := i + 1; j < len(ordered); j++ {
			if got := BetterProbeError(ordered[i], ordered[j]); got != ordered[j] {
				t.Errorf("BetterProbeError(%v, %v) = %v; want %v", ordered[i], ordered[j], got, ordered[j])
			}
			if got := BetterProbeError(ordered[j], ordered[i]); got != ordered[j] {
				t.Errorf("BetterProbeError(%v, %v) = %v; want %v", ordered[j], ordered[i], got, ordered[j])
			}
		}
	}
}

func TestProberPeerRelayTargetsPreservesAmpOffers(t *testing.T) {
	t.Parallel()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	hostKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	makeOffer := func(name, ip string, vni uint32, amp bool) link.RelayOffer {
		return link.RelayOffer{
			Name:          name,
			Candidates:    []link.Candidate{{Type: "host", Host: ip, Port: 41641}},
			VNI:           vni,
			Token:         "bind-" + name,
			TargetHostKey: hostKey,
			PunchToken:    "punch-" + name,
			Amp:           amp,
		}
	}

	offers := []link.RelayOffer{
		makeOffer("inroom-1", "203.0.113.1", 101, false),
		makeOffer("inroom-2", "203.0.113.2", 102, false),
		makeOffer("inroom-3-capped", "203.0.113.3", 103, false),
		makeOffer("amp-1", "198.51.100.1", 201, true),
		makeOffer("amp-2", "198.51.100.2", 202, true),
		makeOffer("amp-3-capped", "198.51.100.3", 203, true),
	}

	p := NewProber(ProberConfig{})
	targets := p.PeerRelayTargets(context.Background(), nil, offers, link.DirectFlagDiag, nil)

	want := []struct {
		detail string
		amp    bool
	}{
		{"via inroom-1", false},
		{"via inroom-2", false},
		{"via amp-1", true},
		{"via amp-2", true},
	}
	if len(targets) != len(want) {
		t.Fatalf("PeerRelayTargets returned %d targets, want %d", len(targets), len(want))
	}
	for i := range want {
		if targets[i].Detail != want[i].detail || targets[i].Amp != want[i].amp {
			t.Fatalf("PeerRelayTargets[%d] = (detail=%q, amp=%v), want (%q, %v)", i, targets[i].Detail, targets[i].Amp, want[i].detail, want[i].amp)
		}
	}
}
