package exitdial

import (
	"context"
	"testing"
	"time"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
)

func TestExitSessionRTT(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		stats       exit.SessionStats
		authElapsed time.Duration
		want        time.Duration
	}{
		{
			name: "min_rtt_preferred",
			stats: exit.SessionStats{
				MinRTT:      5 * time.Millisecond,
				SmoothedRTT: 10 * time.Millisecond,
				LatestRTT:   15 * time.Millisecond,
			},
			authElapsed: 20 * time.Millisecond,
			want:        5 * time.Millisecond,
		},
		{
			name: "smoothed_rtt_when_min_zero",
			stats: exit.SessionStats{
				SmoothedRTT: 10 * time.Millisecond,
				LatestRTT:   15 * time.Millisecond,
			},
			authElapsed: 20 * time.Millisecond,
			want:        10 * time.Millisecond,
		},
		{
			name: "latest_rtt_when_min_and_smoothed_zero",
			stats: exit.SessionStats{
				LatestRTT: 15 * time.Millisecond,
			},
			authElapsed: 20 * time.Millisecond,
			want:        15 * time.Millisecond,
		},
		{
			name:        "fallback_to_auth_elapsed_when_quic_stats_zero",
			stats:       exit.SessionStats{},
			authElapsed: 3 * time.Millisecond,
			want:        3 * time.Millisecond,
		},
		{
			name:        "clamp_zero_elapsed_to_1ns",
			stats:       exit.SessionStats{},
			authElapsed: 0,
			want:        time.Nanosecond,
		},
		{
			name:        "clamp_negative_elapsed_to_1ns",
			stats:       exit.SessionStats{},
			authElapsed: -5 * time.Millisecond,
			want:        time.Nanosecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := exitSessionRTT(tc.stats, tc.authElapsed); got != tc.want {
				t.Fatalf("exitSessionRTT(%+v, %v) = %v, want %v", tc.stats, tc.authElapsed, got, tc.want)
			}
		})
	}
}

func TestConnSessionDelegationAndPositiveRTT(t *testing.T) {
	t.Parallel()

	// Nil receiver and nil sess guards.
	var nilCS *ConnSession
	if st, ok := nilCS.Stats(); ok || st != (exit.SessionStats{}) {
		t.Fatalf("nil ConnSession.Stats() = (%+v, %v), want (zero, false)", st, ok)
	}
	if ch := nilCS.Closed(); ch != nil {
		t.Fatalf("nil ConnSession.Closed() = %v, want nil", ch)
	}

	nilSessCS := NewConnSession(nil, &dial.ExitConn{}, nil)
	if st, ok := nilSessCS.Stats(); ok || st != (exit.SessionStats{}) {
		t.Fatalf("ConnSession(nil sess).Stats() = (%+v, %v), want (zero, false)", st, ok)
	}
	if ch := nilSessCS.Closed(); ch != nil {
		t.Fatalf("ConnSession(nil sess).Closed() = %v, want nil", ch)
	}

	// Live loopback DialExit: RTT must be strictly positive, and ConnSession
	// Stats()/Closed() must delegate to w.sess.
	callerSigner, _ := testSignerAndHostKey(t)
	targetPriv := linktest.TestHostKey(t)
	targetHostKeyLine := linktest.AuthKeyLine(t, targetPriv)

	directPort := startTestExitServer(t, testExitServerOpts{
		targetPriv:   targetPriv,
		callerSigner: callerSigner,
		requireSNI:   true,
	})

	d := NewDialer(DialerConfig{
		Relay:  "127.0.0.1:22",
		Signer: callerSigner,
		NewTransport: func(_ relayssh.RelayClientConfig) link.RelayTransport {
			return newExitStubTransport(
				link.PunchResp{
					OK:      true,
					HostKey: targetHostKeyLine,
					Candidates: []link.Candidate{
						{Type: "host", Host: "127.0.0.1", Port: directPort},
					},
				},
				link.RelayResp{},
			)
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := d.DialExitDirect(ctx, exit.ExitNode{Name: "exit-node", HostKey: targetHostKeyLine})
	if err != nil {
		t.Fatalf("DialExitDirect: %v", err)
	}
	defer res.Session.Close()

	if res.RTT <= 0 {
		t.Fatalf("DialExitDirect RTT = %v, want > 0", res.RTT)
	}

	cs, ok := res.Session.(*ConnSession)
	if !ok {
		t.Fatalf("res.Session type = %T, want *ConnSession", res.Session)
	}
	if _, ok := cs.Stats(); !ok {
		t.Fatal("ConnSession.Stats() returned ok=false on live session")
	}
	if cs.Closed() == nil || cs.Closed() != cs.sess.Closed() {
		t.Fatalf("ConnSession.Closed() = %v, want identical channel to cs.sess.Closed() (%v)", cs.Closed(), cs.sess.Closed())
	}
	select {
	case <-cs.Closed():
		t.Fatal("ConnSession.Closed() already closed while session is live")
	default:
	}

	if err := cs.Close(); err != nil {
		t.Fatalf("ConnSession.Close: %v", err)
	}
	select {
	case <-cs.Closed():
	case <-time.After(2 * time.Second):
		t.Fatal("ConnSession.Closed() did not close after Close()")
	}
}
