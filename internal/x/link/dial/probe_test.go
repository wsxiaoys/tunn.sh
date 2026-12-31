package dial

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

func TestProberPeerRelayMultiCandidateSharedVNIDoesNotSelfUnbind(t *testing.T) {
	t.Parallel()

	echoVerify := func(c ProbeConn) error {
		if _, err := c.Write([]byte("ping")); err != nil {
			return err
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(c, buf); err != nil {
			return err
		}
		if string(buf) != "ping" {
			return errors.New("unexpected echo reply")
		}
		return nil
	}

	t.Run("winning_candidate_cancels_sibling_without_unbinding_until_close", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x223355)
		const bindTok = "tok-prober-shared-win"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-prober-shared", echoBackend)

		candWin := startMockGeneveRelayCand(t, vni, node.Port)
		candLose := startMockGeneveRelayCand(t, vni, 0)

		p := newTestProber(t, nil)
		targets := p.PeerRelayTargets(context.Background(), nil, []link.RelayOffer{{
			Name:          "relay-multi",
			VNI:           vni,
			Token:         bindTok,
			TargetHostKey: node.HostKeyLine,
			PunchToken:    "punch-prober-shared",
			Candidates: []link.Candidate{
				{Type: "host", Host: "127.0.0.1", Port: candWin.port},
				{Type: "host", Host: "127.0.0.1", Port: candLose.port},
			},
		}}, link.DirectFlagDiag, nil)
		if len(targets) != 2 {
			t.Fatalf("PeerRelayTargets returned %d targets, want 2", len(targets))
		}
		if targets[0].guard == nil || targets[0].guard != targets[1].guard {
			t.Fatal("sibling PeerRelayTargets do not share one peerRelayUnbindGuard")
		}

		raceCtx, raceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer raceCancel()
		finishGuards := BeginProbeRace(targets)

		type res struct {
			conn ProbeConn
			err  error
		}
		ch := make(chan res, len(targets))
		for _, tg := range targets {
			go func(tg ProbeTarget) {
				c, err := p.Dial(raceCtx, tg, echoVerify)
				ch <- res{conn: c, err: err}
			}(tg)
		}

		var winner ProbeConn
		for i := 0; i < len(targets); i++ {
			r := <-ch
			if r.err == nil && winner == nil {
				winner = r.conn
				raceCancel()
				continue
			}
			if r.conn != nil {
				_ = r.conn.Close()
			}
		}
		finishGuards()
		if winner == nil {
			t.Fatal("no candidate won peer-relay probe race")
		}

		select {
		case tok := <-candWin.unbinds:
			_ = winner.Close()
			t.Fatalf("candWin received premature GeneveUnbind(%q) while winner alive", tok)
		case tok := <-candLose.unbinds:
			_ = winner.Close()
			t.Fatalf("candLose received premature GeneveUnbind(%q) while sibling winner alive", tok)
		case <-time.After(150 * time.Millisecond):
		}

		if err := echoVerify(winner); err != nil {
			_ = winner.Close()
			t.Fatalf("winner traffic failed after sibling cancel: %v", err)
		}

		_ = winner.Close()
		select {
		case tok := <-candWin.unbinds:
			if tok != bindTok {
				t.Fatalf("candWin GeneveUnbind token = %q, want %q", tok, bindTok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for GeneveUnbind on candWin after winner close")
		}
	})

	t.Run("fallback_winner_cancels_bound_stalled_sibling_without_unbinding_until_close", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x223366)
		const bindTok = "tok-prober-fallback-win"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-prober-fallback", echoBackend)

		// candLose binds first and stalls QUIC; after peerRelayBindFallbackDelay
		// candWin falls back, binds, and wins while candLose is still bound.
		candLose := startMockGeneveRelayCand(t, vni, 0)
		candWin := startMockGeneveRelayCand(t, vni, node.Port)

		p := newTestProber(t, nil)
		targets := p.PeerRelayTargets(context.Background(), nil, []link.RelayOffer{{
			Name:          "relay-fallback",
			VNI:           vni,
			Token:         bindTok,
			TargetHostKey: node.HostKeyLine,
			PunchToken:    "punch-prober-fallback",
			Candidates: []link.Candidate{
				{Type: "host", Host: "127.0.0.1", Port: candLose.port},
				{Type: "host", Host: "127.0.0.1", Port: candWin.port},
			},
		}}, link.DirectFlagDiag, nil)
		if len(targets) != 2 {
			t.Fatalf("PeerRelayTargets returned %d targets, want 2", len(targets))
		}
		var loseTarget, winTarget ProbeTarget
		for _, tg := range targets {
			if tg.Candidate.Port == candLose.port {
				loseTarget = tg
			} else {
				winTarget = tg
			}
		}

		raceCtx, raceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer raceCancel()
		finishGuards := BeginProbeRace(targets)

		loseDone := make(chan error, 1)
		go func() {
			c, err := p.Dial(raceCtx, loseTarget, echoVerify)
			if c != nil {
				_ = c.Close()
			}
			loseDone <- err
		}()

		// Confirm candLose has bound and started QUIC before launching candWin.
		select {
		case <-candLose.quicSeen:
		case <-time.After(2 * time.Second):
			raceCancel()
			t.Fatal("timed out waiting for candLose to bind and start QUIC")
		}

		winner, err := p.Dial(raceCtx, winTarget, echoVerify)
		if err != nil {
			raceCancel()
			<-loseDone
			finishGuards()
			t.Fatalf("candWin fallback Prober.Dial failed: %v", err)
		}

		// Cancel the bound losing sibling and wait for it to fully unwind.
		raceCancel()
		<-loseDone
		finishGuards()

		// Neither candWin nor the canceled bound candLose may emit GeneveUnbind
		// while winner is still open.
		select {
		case tok := <-candWin.unbinds:
			_ = winner.Close()
			t.Fatalf("candWin received premature GeneveUnbind(%q) while winner alive", tok)
		case tok := <-candLose.unbinds:
			_ = winner.Close()
			t.Fatalf("candLose received premature GeneveUnbind(%q) while sibling winner alive", tok)
		case <-time.After(150 * time.Millisecond):
		}

		if err := echoVerify(winner); err != nil {
			_ = winner.Close()
			t.Fatalf("winner traffic failed after bound sibling cancel: %v", err)
		}

		_ = winner.Close()
		for i, ch := range []chan string{candLose.unbinds, candWin.unbinds} {
			select {
			case tok := <-ch:
				if tok != bindTok {
					t.Fatalf("cand%d GeneveUnbind token = %q, want %q", i+1, tok, bindTok)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for GeneveUnbind on cand%d after winner close", i+1)
			}
		}
	})

	t.Run("losing_offer_unbinds_once_all_candidates_exit", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x223377)
		const bindTok = "tok-prober-shared-lose"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-prober-lose", echoBackend)

		cand1 := startMockGeneveRelayCand(t, vni, 0)
		cand2 := startMockGeneveRelayCand(t, vni, 0)

		p := newTestProber(t, nil)
		targets := p.PeerRelayTargets(context.Background(), nil, []link.RelayOffer{{
			Name:          "relay-lose",
			VNI:           vni,
			Token:         bindTok,
			TargetHostKey: node.HostKeyLine,
			PunchToken:    "punch-prober-lose",
			Candidates: []link.Candidate{
				{Type: "host", Host: "127.0.0.1", Port: cand1.port},
				{Type: "host", Host: "127.0.0.1", Port: cand2.port},
			},
		}}, link.DirectFlagDiag, nil)
		if len(targets) != 2 {
			t.Fatalf("PeerRelayTargets returned %d targets, want 2", len(targets))
		}

		raceCtx, raceCancel := context.WithCancel(context.Background())
		finishGuards := BeginProbeRace(targets)

		var wg sync.WaitGroup
		for _, tg := range targets {
			wg.Add(1)
			go func(tg ProbeTarget) {
				defer wg.Done()
				c, _ := p.Dial(raceCtx, tg, nil)
				if c != nil {
					_ = c.Close()
				}
			}(tg)
		}

		for _, ch := range []chan struct{}{cand1.quicSeen, cand2.quicSeen} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				raceCancel()
				wg.Wait()
				finishGuards()
				t.Fatal("timed out waiting for losing candidate to bind and start QUIC")
			}
		}

		raceCancel()
		wg.Wait()
		finishGuards()

		for i, ch := range []chan string{cand1.unbinds, cand2.unbinds} {
			select {
			case tok := <-ch:
				if tok != bindTok {
					t.Fatalf("cand%d GeneveUnbind token = %q, want %q", i+1, tok, bindTok)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for GeneveUnbind on losing cand%d after all candidates exited", i+1)
			}
		}
	})

	t.Run("verify_failure_releases_active_bind_for_sibling_fallback", func(t *testing.T) {
		t.Parallel()
		const vni = uint32(0x223388)
		const bindTok = "tok-prober-verify-fail"

		key := testHostKey(t)
		node := startTestNode(t, key, "punch-prober-verify", echoBackend)

		cand1 := startMockGeneveRelayCand(t, vni, node.Port)
		cand2 := startMockGeneveRelayCand(t, vni, node.Port)

		p := newTestProber(t, nil)
		targets := p.PeerRelayTargets(context.Background(), nil, []link.RelayOffer{{
			Name:          "relay-verify",
			VNI:           vni,
			Token:         bindTok,
			TargetHostKey: node.HostKeyLine,
			PunchToken:    "punch-prober-verify",
			Candidates: []link.Candidate{
				{Type: "host", Host: "127.0.0.1", Port: cand1.port},
				{Type: "host", Host: "127.0.0.1", Port: cand2.port},
			},
		}}, link.DirectFlagDiag, nil)
		if len(targets) != 2 {
			t.Fatalf("PeerRelayTargets returned %d targets, want 2", len(targets))
		}
		var tg1, tg2 ProbeTarget
		for _, tg := range targets {
			if tg.Candidate.Port == cand1.port {
				tg1 = tg
			} else {
				tg2 = tg
			}
		}

		raceCtx, raceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer raceCancel()
		finishGuards := BeginProbeRace(targets)

		verifyEntered := make(chan struct{})
		releaseVerify := make(chan struct{})
		tg1Done := make(chan error, 1)
		go func() {
			c, err := p.Dial(raceCtx, tg1, func(ProbeConn) error {
				close(verifyEntered)
				<-releaseVerify
				return errors.New("simulated diag verify failure")
			})
			if c != nil {
				_ = c.Close()
			}
			tg1Done <- err
		}()

		select {
		case <-verifyEntered:
		case <-time.After(2 * time.Second):
			close(releaseVerify)
			t.Fatal("timed out waiting for tg1 to enter verify")
		}

		// Launch tg2 while tg1 holds active bind inside verify, then fail tg1's verify.
		type winRes struct {
			conn ProbeConn
			err  error
		}
		tg2Ch := make(chan winRes, 1)
		go func() {
			c, err := p.Dial(raceCtx, tg2, echoVerify)
			tg2Ch <- winRes{conn: c, err: err}
		}()

		close(releaseVerify)
		if err := <-tg1Done; err == nil {
			t.Fatal("tg1 unexpectedly succeeded despite verify failure")
		}

		res := <-tg2Ch
		finishGuards()
		if res.err != nil || res.conn == nil {
			t.Fatalf("tg2 fallback after tg1 verify failure: conn=%v err=%v", res.conn, res.err)
		}

		select {
		case tok := <-cand1.unbinds:
			_ = res.conn.Close()
			t.Fatalf("cand1 received premature GeneveUnbind(%q) while tg2 winner alive", tok)
		case tok := <-cand2.unbinds:
			_ = res.conn.Close()
			t.Fatalf("cand2 received premature GeneveUnbind(%q) while tg2 winner alive", tok)
		case <-time.After(100 * time.Millisecond):
		}

		_ = res.conn.Close()
		for i, ch := range []chan string{cand1.unbinds, cand2.unbinds} {
			select {
			case tok := <-ch:
				if tok != bindTok {
					t.Fatalf("cand%d GeneveUnbind token = %q, want %q", i+1, tok, bindTok)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for GeneveUnbind on cand%d after winner close", i+1)
			}
		}
	})
}

func TestProberPeerRelayTargetsAmpBlindSRFLX(t *testing.T) {
	t.Parallel()

	hostKey := authKeyLine(t, testHostKey(t))
	offers := []link.RelayOffer{
		{
			Name:          "inroom-srflx-only",
			Candidates:    []link.Candidate{{Type: "srflx", Host: "198.51.100.50", Port: 41641}},
			VNI:           101,
			Token:         "bind-inroom",
			TargetHostKey: hostKey,
			PunchToken:    "punch-inroom",
			Amp:           false,
		},
		{
			Name:          "amp-srflx-only",
			Candidates:    []link.Candidate{{Type: "srflx", Host: "203.0.113.50", Port: 41641}},
			VNI:           201,
			Token:         "bind-amp",
			TargetHostKey: hostKey,
			PunchToken:    "punch-amp",
			Amp:           true,
		},
	}

	p := NewProber(ProberConfig{})

	// With callerSrflx == nil (symmetric NAT or STUN unavailable), AMP srflx-only
	// offers must be preserved while non-AMP cone srflx-only offers are skipped.
	blindTargets := p.PeerRelayTargets(context.Background(), nil, offers, link.DirectFlagDiag, nil)
	if len(blindTargets) != 1 {
		t.Fatalf("PeerRelayTargets(callerSrflx=nil) returned %d targets, want 1 (%+v)", len(blindTargets), blindTargets)
	}
	if blindTargets[0].Detail != "via amp-srflx-only" || !blindTargets[0].Amp {
		t.Fatalf("PeerRelayTargets(callerSrflx=nil)[0] = (detail=%q, amp=%v), want (%q, true)", blindTargets[0].Detail, blindTargets[0].Amp, "via amp-srflx-only")
	}
	if blindTargets[0].Timeout != candidateDialTimeout {
		t.Fatalf("AMP srflx timeout = %s, want %s", blindTargets[0].Timeout, candidateDialTimeout)
	}

	// With callerSrflx != nil, both offers are preserved.
	callerSrflx := &link.Candidate{Type: "srflx", Host: "192.0.2.10", Port: 50000}
	allTargets := p.PeerRelayTargets(context.Background(), callerSrflx, offers, link.DirectFlagDiag, nil)
	if len(allTargets) != 2 {
		t.Fatalf("PeerRelayTargets(callerSrflx!=nil) returned %d targets, want 2", len(allTargets))
	}
}

func TestProberPeerRelayTargetsDisables0RTTWithCachedTicket(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	hostKey := authKeyLine(t, key)

	store := newMemCacheStore()
	seed, err := json.Marshal(ticketFile{
		Entries: map[string]ticketEntry{
			ticketCacheKey(pub): {
				Ticket: []byte("dummy-ticket"),
				State:  []byte("dummy-state"),
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal ticket seed: %v", err)
	}
	if err := store.Update(ticketCacheNamespace, func([]byte) ([]byte, error) { return seed, nil }); err != nil {
		t.Fatalf("seed ticket cache: %v", err)
	}

	p := NewProber(ProberConfig{Cache: store})
	if !p.HasCachedTicket(hostKey) {
		t.Fatal("HasCachedTicket = false; want true after seeding ticket cache")
	}

	offers := []link.RelayOffer{
		{
			Name:          "inroom-1",
			Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41641}},
			VNI:           301,
			Token:         "bind-inroom",
			TargetHostKey: hostKey,
			PunchToken:    "punch-inroom",
			Amp:           false,
		},
		{
			Name:          "amp-1",
			Candidates:    []link.Candidate{{Type: "srflx", Host: "203.0.113.51", Port: 41641}},
			VNI:           302,
			Token:         "bind-amp",
			TargetHostKey: hostKey,
			PunchToken:    "punch-amp",
			Amp:           true,
		},
	}

	targets := p.PeerRelayTargets(context.Background(), nil, offers, link.DirectFlagDiag, nil)
	if len(targets) != 2 {
		t.Fatalf("PeerRelayTargets returned %d targets, want 2", len(targets))
	}
	for i, tg := range targets {
		if tg.Allow0RTT {
			t.Fatalf("targets[%d] (%s): Allow0RTT = true; want false even with cached TLS ticket", i, tg.Detail)
		}
		if tg.tlsx == nil || tg.tlsx.ClientSessionCache == nil {
			t.Fatalf("targets[%d] (%s): tlsx.ClientSessionCache = nil; want non-nil for 1-RTT resumption", i, tg.Detail)
		}
	}
}
