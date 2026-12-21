package tnet_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/relayproto"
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
		dev, err := f.mesh.AddDevice(f.room, cl.Key, cl.Label, store.KindApp)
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

	// 3) Key already registered as non-app (room admin) -> PairError{Code: CodeDenied}.
	cAdmin, err := tnet.Open(ctx, tnet.Config{Signer: f.adminSigner})
	if err != nil {
		t.Fatal(err)
	}
	defer cAdmin.Close()

	_, err = cAdmin.Pair(ctx, tnet.PairOptions{
		Link: f.pairingLink("unused-token"),
	})
	pe = nil
	if !errors.As(err, &pe) || pe.Code != relayproto.CodeDenied {
		t.Fatalf("non-app key err = %v, want *PairError with code %q", err, relayproto.CodeDenied)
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
		dev, err := f.mesh.AddDevice(f.room, cl.Key, cl.Label, store.KindApp)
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

// Not parallel: measures process-wide runtime.NumGoroutine baseline.
func TestPairAndCloseNoGoroutineLeak(t *testing.T) {
	f := newEdgePairFixture(t, "tunn.sh")

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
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
		dev, err := f.mesh.AddDevice(f.room, cl.Key, cl.Label, store.KindApp)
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

	deadline := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		if runtime.NumGoroutine() <= base {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutine count did not return to baseline %d (got %d)", base, runtime.NumGoroutine())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
