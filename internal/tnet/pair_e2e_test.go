package tnet_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/relayproto"
	"tunn.sh/internal/server"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/store"
	"tunn.sh/internal/tnet"
)

type edgePairFixture struct {
	mesh        *mesh.Mesh
	reg         *pair.Registry
	room        string
	wsURL       string
	adminSigner ssh.Signer
}

func newEdgePairFixture(t *testing.T, jump string) *edgePairFixture {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	adminSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	reg := pair.New()
	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh:    m,
		Pair:    reg,
		Origins: []string{"https://app.tunn.sh"},
		Jump:    jump,
	}).Handler())
	t.Cleanup(srv.Close)
	return &edgePairFixture{
		mesh:        m,
		reg:         reg,
		room:        r.ID,
		wsURL:       "ws" + strings.TrimPrefix(srv.URL, "http"),
		adminSigner: adminSigner,
	}
}

func (f *edgePairFixture) pairingLink(secret string) string {
	return "https://app.tunn.sh/#t=" + url.QueryEscape(secret) + "&relay=" + url.QueryEscape(f.wsURL)
}

func TestPairEndToEndPersistReopenLogout(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "jump.example")
	dir := t.TempDir()

	c, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open unpaired: %v", err)
	}
	defer c.Close()

	if c.Paired() {
		t.Fatal("expected unpaired initially")
	}

	link := f.reg.Create(f.room, pair.KindDevice)
	pendingCh := make(chan string, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type pairRes struct {
		st  tnet.Status
		err error
	}
	resCh := make(chan pairRes, 1)
	go func() {
		st, err := c.Pair(ctx, tnet.PairOptions{
			Link:  f.pairingLink(link.Secret),
			Label: "My Laptop",
			OnPending: func(fp string) {
				pendingCh <- fp
			},
		})
		resCh <- pairRes{st: st, err: err}
	}()

	var gotFP string
	select {
	case gotFP = <-pendingCh:
	case r := <-resCh:
		t.Fatalf("Pair finished before pending: st=%+v err=%v", r.st, r.err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for pending callback")
	}
	if !strings.HasPrefix(gotFP, "SHA256:") {
		t.Fatalf("pending fingerprint = %q, want SHA256:...", gotFP)
	}

	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	res := <-resCh
	if res.err != nil {
		t.Fatalf("Pair: %v", res.err)
	}
	if !c.Paired() {
		t.Fatal("Paired() = false after Pair")
	}
	if res.st.Relay != "jump.example" || res.st.Room != f.room || res.st.Self != "my-laptop" {
		t.Fatalf("unexpected status after Pair: %+v", res.st)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("expected state.json on disk: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen from Dir restores paired state.
	c2, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer c2.Close()

	if !c2.Paired() {
		t.Fatal("reopened client Paired() = false, want true")
	}
	if st := c2.Status(); st.Relay != "jump.example" || st.Room != f.room || st.Self != "my-laptop" {
		t.Fatalf("reopened status = %+v", st)
	}

	// Logout deletes persisted state and resets client to unpaired.
	if err := c2.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if c2.Paired() {
		t.Fatal("Paired() = true after Logout")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state.json after Logout = %v, want os.ErrNotExist", err)
	}
	if _, err := c2.Nodes(context.Background()); !errors.Is(err, tnet.ErrNotPaired) {
		t.Fatalf("Nodes after Logout = %v, want ErrNotPaired", err)
	}
}

func TestPairErrorCodes(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "tunn.sh")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1) Invalid pairing token -> PairError{Code: CodePairing}.
	c, err := tnet.Open(ctx, tnet.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.Pair(ctx, tnet.PairOptions{
		Link:  f.pairingLink("bogus-token"),
		Label: "dev",
	})
	var pe *tnet.PairError
	if !errors.As(err, &pe) || pe.Code != relayproto.CodePairing {
		t.Fatalf("bad token err = %v, want *PairError with code %q", err, relayproto.CodePairing)
	}
	if c.Paired() {
		t.Fatal("client should remain unpaired on error")
	}

	// 2) Denied by room admin -> pending fires, then PairError{Code: CodePairing}.
	denyLink := f.reg.Create(f.room, pair.KindDevice)
	pendingCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(denyLink.Secret),
			Label:     "dev",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		errCh <- err
	}()
	select {
	case <-pendingCh:
	case err := <-errCh:
		t.Fatalf("Pair returned before pending: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for pending")
	}
	denyLink.Deny()
	err = <-errCh
	pe = nil
	if !errors.As(err, &pe) || pe.Code != relayproto.CodePairing {
		t.Fatalf("denied err = %v, want *PairError with code %q", err, relayproto.CodePairing)
	}

	// 3) Key already registered as node-only (not a device) -> PairError{Code: CodeDenied}.
	_, nodePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, err := ssh.NewSignerFromKey(nodePriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.mesh.AddNode(f.room, store.KeyString(nodeSigner.PublicKey()), "node-only"); err != nil {
		t.Fatal(err)
	}
	cNode, err := tnet.Open(ctx, tnet.Config{Signer: nodeSigner})
	if err != nil {
		t.Fatal(err)
	}
	defer cNode.Close()

	_, err = cNode.Pair(ctx, tnet.PairOptions{
		Link: f.pairingLink("unused-token"),
	})
	pe = nil
	if !errors.As(err, &pe) || pe.Code != relayproto.CodeDenied {
		t.Fatalf("node-only key err = %v, want *PairError with code %q", err, relayproto.CodeDenied)
	}
}

func TestPairCancelWhilePending(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "tunn.sh")
	c, err := tnet.Open(context.Background(), tnet.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	link := f.reg.Create(f.room, pair.KindDevice)
	pctx, cancel := context.WithCancel(context.Background())
	pendingCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(pctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "dev",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		errCh <- err
	}()

	select {
	case <-pendingCh:
		cancel()
	case err := <-errCh:
		t.Fatalf("Pair returned before pending: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending")
	}

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Pair after cancel = %v, want context.Canceled", err)
	}
	if c.Paired() {
		t.Fatal("client should remain unpaired after cancel")
	}
}

func TestPairWithPresuppliedSigner(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "jump.custom")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	wantFP := ssh.FingerprintSHA256(signer.PublicKey())

	c, err := tnet.Open(context.Background(), tnet.Config{Signer: signer})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	link := f.reg.Create(f.room, pair.KindDevice)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pendingFP := make(chan string, 1)
	resCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "iphone",
			OnPending: func(fp string) { pendingFP <- fp },
		})
		resCh <- err
	}()

	gotFP := <-pendingFP
	if gotFP != wantFP {
		t.Fatalf("Pair reused wrong key: got fp %q, want %q", gotFP, wantFP)
	}
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-resCh; err != nil {
		t.Fatalf("Pair with pre-supplied signer: %v", err)
	}
	if st := c.Status(); st.Relay != "jump.custom" || st.Room != f.room || st.Self != "iphone" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestPairWithPresuppliedSignerAndDirDoesNotWriteCorruptState(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "jump.custom")
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	c, err := tnet.Open(context.Background(), tnet.Config{Signer: signer, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	link := f.reg.Create(f.room, pair.KindDevice)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pendingCh := make(chan struct{}, 1)
	resCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "iphone",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		resCh <- err
	}()

	<-pendingCh
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-resCh; err != nil {
		t.Fatalf("Pair: %v", err)
	}

	// Must not write a keyless state.json that would fail subsequent Open(Dir).
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state.json stat = %v, want os.ErrNotExist", err)
	}
	c2, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen Dir after external-signer Pair: %v", err)
	}
	_ = c2.Close()
}

func TestPairCloseWhilePendingReturnsErrClosed(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "tunn.sh")
	c, err := tnet.Open(context.Background(), tnet.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	link := f.reg.Create(f.room, pair.KindDevice)
	pendingCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(context.Background(), tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "dev",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		errCh <- err
	}()

	select {
	case <-pendingCh:
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	case err := <-errCh:
		t.Fatalf("Pair returned before pending: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending")
	}

	if err := <-errCh; !errors.Is(err, tnet.ErrClosed) {
		t.Fatalf("Pair after Client.Close = %v, want ErrClosed", err)
	}
}

func TestRePairAfterLogoutAndRelayChangeClearsHostKeyPin(t *testing.T) {
	t.Parallel()
	f1 := newEdgePairFixture(t, "relay-a.example")
	f2 := newEdgePairFixture(t, "relay-b.example")
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	approvePair := func(c *tnet.Client, f *edgePairFixture, label string) tnet.Status {
		t.Helper()
		link := f.reg.Create(f.room, pair.KindDevice)
		pendingCh := make(chan struct{}, 1)
		type res struct {
			st  tnet.Status
			err error
		}
		resCh := make(chan res, 1)
		go func() {
			st, err := c.Pair(ctx, tnet.PairOptions{
				Link:      f.pairingLink(link.Secret),
				Label:     label,
				OnPending: func(string) { pendingCh <- struct{}{} },
			})
			resCh <- res{st: st, err: err}
		}()
		select {
		case <-pendingCh:
		case r := <-resCh:
			t.Fatalf("Pair finished before pending: %+v %v", r.st, r.err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for pending")
		}
		if err := link.Approve(func(cl pair.Claim) (string, error) {
			dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
			return dev.Name, err
		}); err != nil {
			t.Fatal(err)
		}
		r := <-resCh
		if r.err != nil {
			t.Fatalf("Pair(%s): %v", label, r.err)
		}
		return r.st
	}

	c, err := tnet.Open(ctx, tnet.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	st1 := approvePair(c, f1, "first")
	if st1.Relay != "relay-a.example" || st1.Room != f1.room {
		t.Fatalf("st1 = %+v", st1)
	}

	// Logout, then re-pair to f1.
	if err := c.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if c.Paired() {
		t.Fatal("expected unpaired after Logout")
	}
	st2 := approvePair(c, f1, "second")
	if !c.Paired() || st2.Relay != "relay-a.example" || st2.Room != f1.room {
		t.Fatalf("st2 = %+v", st2)
	}

	// Seed a persisted host_key_pin in state.json for relay-a.example, reopen,
	// then re-pair to f2 (relay-b.example) and verify stale host_key_pin is cleared.
	_, relayAPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	relayASigner, err := ssh.NewSignerFromKey(relayAPriv)
	if err != nil {
		t.Fatal(err)
	}
	relayAPin := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(relayASigner.PublicKey())))
	statePath := filepath.Join(dir, "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	injected := strings.Replace(string(raw), `"device_name":`, `"host_key_pin": "`+relayAPin+"\",\n  \"device_name\":", 1)
	if err := os.WriteFile(statePath, []byte(injected), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()

	c2, err := tnet.Open(ctx, tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen with pin: %v", err)
	}
	defer c2.Close()

	st3 := approvePair(c2, f2, "third")
	if st3.Relay != "relay-b.example" || st3.Room != f2.room {
		t.Fatalf("st3 = %+v", st3)
	}
	rawAfter, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawAfter), relayAPin) {
		t.Fatalf("stale relay-a host_key_pin was not cleared after relay change:\n%s", rawAfter)
	}
}

func TestConcurrentPairLogoutNodesRace(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "127.0.0.1:1")
	c, err := tnet.Open(context.Background(), tnet.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 5 {
			link := f.reg.Create(f.room, pair.KindDevice)
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = c.Pair(pctx, tnet.PairOptions{
					Link:  f.pairingLink(link.Secret),
					Label: "racer",
					OnPending: func(string) {
						_ = link.Approve(func(cl pair.Claim) (string, error) {
							dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
							return dev.Name, err
						})
					},
				})
			}()
			<-done
			pcancel()
		}
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			_ = c.Logout(ctx)
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			_ = c.Paired()
			_ = c.Status()
			_ = c.RelayTransport("box.tunn", "22")
			nctx, ncancel := context.WithTimeout(ctx, 20*time.Millisecond)
			_, _ = c.Nodes(nctx)
			ncancel()
		}
	}()
	wg.Wait()
}

// Not parallel: measures process-wide runtime.NumGoroutine baseline.
func TestPairAndCloseNoGoroutineLeak(t *testing.T) {
	f := newEdgePairFixture(t, "tunn.sh")

	runtime.GC()
	runtime.Gosched()
	base := runtime.NumGoroutine()

	c, err := tnet.Open(context.Background(), tnet.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	link := f.reg.Create(f.room, pair.KindDevice)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pendingCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "leak-check",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		errCh <- err
	}()

	<-pendingCh
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if err := c.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		runtime.GC()
		if runtime.NumGoroutine() <= base {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("goroutine count did not return to baseline %d (got %d)", base, runtime.NumGoroutine())
		}
	}
}

func TestECDSAP256PairRelayDialAnd443AuthEndToEnd(t *testing.T) {
	t.Parallel()

	srv, err := server.New(server.Config{
		Addr:        "",
		WebAddr:     "127.0.0.1:0",
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
		WebOrigins:  []string{"https://app.tunn.sh"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}
	t.Cleanup(func() { _ = sshLn.Close() })
	go func() { _ = srv.SSH.Serve(sshLn) }()

	webSrv := httptest.NewServer(srv.Web.Handler)
	t.Cleanup(webSrv.Close)

	_, adminPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	adminSigner, err := ssh.NewSignerFromKey(adminPriv)
	if err != nil {
		t.Fatal(err)
	}
	room, err := srv.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}

	// Build a hardware-equivalent ecdsa-sha2-nistp256 device signer.
	p256Priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p256Signer, err := ssh.NewSignerFromKey(p256Priv)
	if err != nil {
		t.Fatal(err)
	}
	wantFP := ssh.FingerprintSHA256(p256Signer.PublicKey())

	c, err := tnet.Open(context.Background(), tnet.Config{
		Relay:  sshLn.Addr().String(),
		Signer: p256Signer,
	})
	if err != nil {
		t.Fatalf("tnet.Open(P-256): %v", err)
	}
	defer c.Close()

	// 1. Pair over /v1/pair using the P-256 signer.
	wsURL := "ws" + strings.TrimPrefix(webSrv.URL, "http")
	link := srv.Pair.Create(room.ID, pair.KindDevice)
	pairLink := "https://app.tunn.sh/#t=" + url.QueryEscape(link.Secret) + "&relay=" + url.QueryEscape(wsURL)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pendingFP := make(chan string, 1)
	pairErrCh := make(chan error, 1)
	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:      pairLink,
			Label:     "iPhone Physical",
			OnPending: func(fp string) { pendingFP <- fp },
		})
		pairErrCh <- err
	}()

	select {
	case fp := <-pendingFP:
		if fp != wantFP {
			t.Fatalf("pending fp = %q, want %q", fp, wantFP)
		}
	case err := <-pairErrCh:
		t.Fatalf("Pair returned before pending: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for pending")
	}

	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := srv.Mesh.EnrollDevice(room.ID, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if err := <-pairErrCh; err != nil {
		t.Fatalf("Pair(P-256): %v", err)
	}

	// 2. Re-open targeting the local SSH relay directly and call Nodes() over SSH.
	cRelay, err := tnet.Open(ctx, tnet.Config{
		Relay:  sshLn.Addr().String(),
		Signer: p256Signer,
	})
	if err != nil {
		t.Fatalf("tnet.Open(relay): %v", err)
	}
	defer cRelay.Close()

	if _, err := cRelay.Nodes(ctx); err != nil {
		t.Fatalf("cRelay.Nodes(P-256) failed: %v", err)
	}
	if st := cRelay.Status(); st.Room != room.ID || st.Self != "iphone-physical" {
		t.Fatalf("relay status = %+v, want room=%q self=iphone-physical", st, room.ID)
	}

	// 3. :443 WebSocket SSH upgrade authenticates with the paired P-256 signer.
	webAddr := strings.TrimPrefix(webSrv.URL, "http://")
	wsConn, err := ssh443.DialWS(ctx, webAddr, p256Signer)
	if err != nil {
		t.Fatalf("ssh443.DialWS(P-256) failed: %v", err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(wsConn, webAddr, &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(p256Signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		_ = wsConn.Close()
		t.Fatalf("ssh.NewClientConn over :443 (P-256): %v", err)
	}
	wsClient := ssh.NewClient(cc, chans, reqs)
	defer wsClient.Close()

	sess, err := wsClient.NewSession()
	if err != nil {
		t.Fatalf("NewSession over :443: %v", err)
	}
	defer sess.Close()
	out, err := sess.CombinedOutput("info --json")
	if err != nil {
		t.Fatalf("info --json over :443 (P-256): %v (out=%q)", err, string(out))
	}
	if !strings.Contains(string(out), room.ID) {
		t.Fatalf(":443 info --json = %q, want room %q", string(out), room.ID)
	}
}

func TestPairStaleCompletionAfterLogoutDoesNotResurrect(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "jump.example")
	dir := t.TempDir()

	c, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	link := f.reg.Create(f.room, pair.KindDevice)
	pendingCh := make(chan struct{}, 1)
	resCh := make(chan error, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "stale-dev",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		resCh <- err
	}()

	select {
	case <-pendingCh:
	case err := <-resCh:
		t.Fatalf("Pair finished before pending: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for pending")
	}

	if err := c.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	_ = link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	})

	select {
	case err := <-resCh:
		if err == nil {
			t.Fatal("stale in-flight Pair succeeded after Logout, expected error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stale in-flight Pair did not exit promptly after Logout")
	}

	if c.Paired() {
		t.Fatal("stale in-flight Pair resurrected Paired()=true after Logout")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale in-flight Pair resurrected state.json after Logout: stat err=%v", err)
	}
}

func TestConcurrentPairDoesNotMintDuplicateKeysOrDevices(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "jump.example")
	dir := t.TempDir()

	c, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const racers = 4
	links := make([]*pair.Link, racers)
	for i := range racers {
		links[i] = f.reg.Create(f.room, pair.KindDevice)
	}

	firstPending := make(chan struct{})
	var pendingOnce sync.Once
	var enrolled atomic.Int32

	type outcome struct {
		idx int
		err error
	}
	resCh := make(chan outcome, racers)

	go func() {
		_, err := c.Pair(ctx, tnet.PairOptions{
			Link:  f.pairingLink(links[0].Secret),
			Label: "device-0",
			OnPending: func(string) {
				pendingOnce.Do(func() { close(firstPending) })
			},
		})
		resCh <- outcome{idx: 0, err: err}
	}()

	select {
	case <-firstPending:
	case o := <-resCh:
		t.Fatalf("first Pair returned early: %v", o.err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for first Pair pending")
	}

	for i := 1; i < racers; i++ {
		i := i
		go func() {
			_, err := c.Pair(ctx, tnet.PairOptions{
				Link:  f.pairingLink(links[i].Secret),
				Label: "device-dup",
				OnPending: func(string) {
					_ = links[i].Approve(func(cl pair.Claim) (string, error) {
						enrolled.Add(1)
						dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
						return dev.Name, err
					})
				},
			})
			resCh <- outcome{idx: i, err: err}
		}()
	}

	time.Sleep(150 * time.Millisecond)
	if err := links[0].Approve(func(cl pair.Claim) (string, error) {
		enrolled.Add(1)
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("Approve link 0: %v", err)
	}

	var successes int
	for range racers {
		o := <-resCh
		if o.err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent Pair successes = %d, want 1", successes)
	}
	if got := enrolled.Load(); got != 1 {
		t.Fatalf("concurrent Pair enrolled %d devices (duplicate keys minted), want 1", got)
	}
}

func TestPairCustomRelayFallbackWhenWelcomeJumpEmpty(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "")
	dir := t.TempDir()

	c, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	link := f.reg.Create(f.room, pair.KindDevice)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pendingCh := make(chan struct{}, 1)
	type pairRes struct {
		st  tnet.Status
		err error
	}
	resCh := make(chan pairRes, 1)
	go func() {
		st, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "selfhosted-dev",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		resCh <- pairRes{st: st, err: err}
	}()

	<-pendingCh
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatal(err)
	}

	res := <-resCh
	if res.err != nil {
		t.Fatalf("Pair: %v", res.err)
	}
	if res.st.Relay != "127.0.0.1" {
		t.Fatalf("Pair with empty welcome.Jump and &relay=%s got Relay=%q, want %q", f.wsURL, res.st.Relay, "127.0.0.1")
	}
	_ = c.Close()

	c2, err := tnet.Open(ctx, tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer c2.Close()
	if got := c2.Status().Relay; got != "127.0.0.1" {
		t.Fatalf("reopened Relay=%q, want 127.0.0.1", got)
	}
}

func TestPairPreservesExplicitConfigRelayWhenWelcomeJumpEmpty(t *testing.T) {
	t.Parallel()
	f := newEdgePairFixture(t, "")
	dir := t.TempDir()

	c, err := tnet.Open(context.Background(), tnet.Config{
		Relay: "pinned.example:2222",
		Dir:   dir,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	link := f.reg.Create(f.room, pair.KindDevice)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pendingCh := make(chan struct{}, 1)
	type pairRes struct {
		st  tnet.Status
		err error
	}
	resCh := make(chan pairRes, 1)
	go func() {
		st, err := c.Pair(ctx, tnet.PairOptions{
			Link:      f.pairingLink(link.Secret),
			Label:     "pinned-dev",
			OnPending: func(string) { pendingCh <- struct{}{} },
		})
		resCh <- pairRes{st: st, err: err}
	}()

	<-pendingCh
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := f.mesh.EnrollDevice(f.room, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatal(err)
	}

	res := <-resCh
	if res.err != nil {
		t.Fatalf("Pair: %v", res.err)
	}
	if res.st.Relay != "pinned.example:2222" {
		t.Fatalf("Pair with explicit Config.Relay and empty welcome.Jump got Relay=%q, want %q", res.st.Relay, "pinned.example:2222")
	}
}

func TestWatchNodesPinsAndPersistsTOFUHostKey(t *testing.T) {
	t.Parallel()
	srv, err := server.New(server.Config{
		Addr:        "",
		WebAddr:     "127.0.0.1:0",
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
		WebOrigins:  []string{"https://app.tunn.sh"},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sshLn.Close() })
	go func() { _ = srv.SSH.Serve(sshLn) }()

	_, adminPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	adminSigner, err := ssh.NewSignerFromKey(adminPriv)
	if err != nil {
		t.Fatal(err)
	}
	room, err := srv.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}

	_, devPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	devSigner, err := ssh.NewSignerFromKey(devPriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Mesh.EnrollDevice(room.ID, store.KeyString(devSigner.PublicKey()), "watcher"); err != nil {
		t.Fatal(err)
	}

	block, err := ssh.MarshalPrivateKey(devPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	stateJSON := `{"private_key_pem":` + `"` + strings.ReplaceAll(string(pem.EncodeToMemory(block)), "\n", `\n`) + `","relay":"` + sshLn.Addr().String() + `","room":"` + room.ID + `","device_name":"watcher"}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(stateJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := tnet.Open(context.Background(), tnet.Config{Dir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := c.WatchNodes(wctx, func([]byte) {
		wcancel()
	}); err != nil {
		t.Fatalf("WatchNodes: %v", err)
	}

	if got := c.Status().RelayHostKey; !strings.HasPrefix(got, "ssh-") {
		t.Fatalf("Status().RelayHostKey after WatchNodes = %q, want ssh-* TOFU key", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"host_key_pin": "ssh-`) {
		t.Fatalf("WatchNodes did not persist TOFU host_key_pin to state.json:\n%s", raw)
	}
}
