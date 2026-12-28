package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/testport"
)

// fakeNodeHostKey is the host key a fake node announces in its hello.
const fakeNodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeNodeHostKey"

// mintSigner returns a fresh ed25519 SSH signer and its store key string.
func mintSigner(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, store.KeyString(signer.PublicKey())
}

// mintHostKeyPEM generates an ed25519 host key encoded as OpenSSH PEM along
// with its corresponding gossh.Signer.
func mintHostKeyPEM(t *testing.T) ([]byte, gossh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block), signer
}

// sessionKeyPair returns a fresh SSH public key and its store key string.
func sessionKeyPair(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()
	signer, key := mintSigner(t)
	return signer.PublicKey(), key
}

// testKey returns a fresh ed25519 public key in store string form.
func testKey(t *testing.T) string {
	t.Helper()
	_, key := mintSigner(t)
	return key
}

// badAuthSigner simulates malformed or unverified SSH publickey auth attempts:
// advertising pub while signing with wrongSigner, corrupting a signature byte,
// or declining to sign (to trigger fallback to keyboard-interactive).
type badAuthSigner struct {
	pub         gossh.PublicKey
	wrongSigner gossh.Signer
	corrupt     bool
	decline     bool
	signCalls   *atomic.Int32
}

func (s badAuthSigner) PublicKey() gossh.PublicKey {
	if s.pub != nil {
		return s.pub
	}
	return s.wrongSigner.PublicKey()
}

func (s badAuthSigner) Sign(r io.Reader, data []byte) (*gossh.Signature, error) {
	if s.signCalls != nil {
		s.signCalls.Add(1)
	}
	if s.decline {
		return nil, errors.New("declined to sign")
	}
	sig, err := s.wrongSigner.Sign(r, data)
	if err != nil {
		return nil, err
	}
	if s.corrupt && len(sig.Blob) > 0 {
		sig.Blob[0] ^= 0xff
	}
	return sig, nil
}

// newSSHTestServer creates a Server from cfg (defaulting HostKeyPath and Public
// when empty) and closes it on test cleanup.
func newSSHTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	if cfg.HostKeyPath == "" && len(cfg.HostKeyPEM) == 0 {
		cfg.HostKeyPath = filepath.Join(t.TempDir(), "host_ed25519")
	}
	if cfg.Public == "" {
		cfg.Public = "tunn.sh"
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// newLocalMeshServer creates a lightweight in-memory Server with one room owned
// by a fresh admin device key.
func newLocalMeshServer(t *testing.T) (*Server, string, ssh.PublicKey, string) {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	return &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}, room.ID, adminPK, adminKey
}

// listenSSHTest binds an ephemeral loopback listener and serves s.SSH on it
// (wrapping with s.WrapSSHListener when wrap is true).
func listenSSHTest(t *testing.T, s *Server, wrap bool) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	serveLn := ln
	if wrap {
		serveLn = s.WrapSSHListener(ln)
	}
	go func() { _ = s.SSH.Serve(serveLn) }()
	return ln
}

// startSSHTestServer starts an in-process SSH server on a loopback ephemeral
// port and returns the server and its listener address.
func startSSHTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := newSSHTestServer(t, Config{})
	return s, listenSSHTest(t, s, false).Addr().String()
}

// freeEdgeAddr returns a loopback TCP HOST:PORT nothing listens on.
func freeEdgeAddr(t *testing.T) string {
	t.Helper()
	return testport.FreeTCPAddr(t)
}

// freeUDPAddr returns a loopback UDP HOST:PORT nothing listens on.
func freeUDPAddr(t *testing.T) string {
	t.Helper()
	return testport.FreeUDPAddr(t)
}

// newRedisServer builds a server on mr with inter-edge address edgeAddr.
func newRedisServer(t *testing.T, mr *miniredis.Miniredis, edgeAddr string) *Server {
	t.Helper()
	return newRedisServerIn(t, mr, edgeAddr, "")
}

// newRedisServerIn builds a Redis-backed server with inter-edge address and region.
func newRedisServerIn(t *testing.T, mr *miniredis.Miniredis, edgeAddr, region string) *Server {
	t.Helper()
	return newSSHTestServer(t, Config{
		RedisURL:   "redis://" + mr.Addr(),
		EdgeAddr:   edgeAddr,
		EdgeRegion: region,
	})
}

// leaseIn reads node key's lease JSON from mr, waiting until it exists.
func leaseIn(t *testing.T, mr *miniredis.Miniredis, key string) map[string]any {
	t.Helper()
	var raw string
	waitFor(t, "node lease", func() bool { raw, _ = mr.Get("tunn:node:" + key); return raw != "" })
	var l map[string]any
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

// waitFor polls cond until true or the default 2s timeout expires.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForTimeout(t, what, 2*time.Second, cond)
}

// waitForTimeout polls cond every 2ms until true or timeout expires.
func waitForTimeout(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func mustCreateRoom(t *testing.T, s *Server, adminKey string) store.Room {
	t.Helper()
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	return room
}

func mustAddNode(t *testing.T, s *Server, roomID, key, name string) store.Node {
	t.Helper()
	nd, err := s.Mesh.AddNode(roomID, key, name)
	if err != nil {
		t.Fatalf("AddNode(%q): %v", name, err)
	}
	return nd
}

func mustAddDevice(t *testing.T, s *Server, roomID, key, name string) store.Device {
	t.Helper()
	dev, err := s.Mesh.AddDevice(roomID, key, name)
	if err != nil {
		t.Fatalf("AddDevice(%q): %v", name, err)
	}
	return dev
}

func mustEnrollDevice(t *testing.T, s *Server, roomID, key, name string) store.Device {
	t.Helper()
	dev, err := s.Mesh.EnrollDevice(roomID, key, name)
	if err != nil {
		t.Fatalf("EnrollDevice(%q): %v", name, err)
	}
	return dev
}

func tcpAddr(ip string, port int) *net.TCPAddr {
	return &net.TCPAddr{IP: net.ParseIP(ip), Port: port}
}

func assertContainsAll(t *testing.T, label, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s missing %q:\n%s", label, want, got)
		}
	}
}

func sshClientConfigForUser(user string, signer gossh.Signer) *gossh.ClientConfig {
	return &gossh.ClientConfig{
		User:            user,
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
}

func sshClientConfig(signer gossh.Signer) *gossh.ClientConfig {
	return sshClientConfigForUser("tunn", signer)
}

// dialSSHAs connects an SSH client to addr as user using signer and closes it
// on cleanup.
func dialSSHAs(t *testing.T, addr, user string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	c, err := gossh.Dial("tcp", addr, sshClientConfigForUser(user, signer))
	if err != nil {
		t.Fatalf("ssh dial %s@%s: %v", user, addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dialSSH connects an SSH client to addr as "tunn" using signer and closes it
// on cleanup.
func dialSSH(t *testing.T, addr string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	return dialSSHAs(t, addr, "tunn", signer)
}

// dialSSHWithPrefix connects TCP to addr, writes prefix (e.g. a PROXY v1
// header) before the SSH handshake, and returns the resulting SSH client.
func dialSSHWithPrefix(t *testing.T, addr, prefix string, signer gossh.Signer) (*gossh.Client, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if prefix != "" {
		if _, err := io.WriteString(conn, prefix); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	cc, chans, reqs, err := gossh.NewClientConn(conn, addr, sshClientConfig(signer))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = cc.Close()
		return nil, err
	}
	return gossh.NewClient(cc, chans, reqs), nil
}

// runSSH runs cmd (or a non-PTY shell when cmd == "") on c and returns stdout,
// stderr, and the exit code.
func runSSH(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	return runSSHInput(t, c, cmd, nil)
}

func runSSHInput(t *testing.T, c *gossh.Client, cmd string, stdin io.Reader) (string, string, int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if stdin != nil {
		sess.Stdin = stdin
	}
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if cmd == "" {
		err = sess.Shell()
		if err == nil {
			err = sess.Wait()
		}
	} else {
		err = sess.Run(cmd)
	}
	code := 0
	if err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%q: %v", cmd, err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

func mustRunSSH(t *testing.T, c *gossh.Client, cmd string) string {
	t.Helper()
	out, stderr, code := runSSH(t, c, cmd)
	if code != 0 || stderr != "" {
		t.Fatalf("%q = (code=%d, stderr=%q, out=%q), want exit 0 with empty stderr", cmd, code, stderr, out)
	}
	return out
}

func runSSHShell(t *testing.T, addr string, signer gossh.Signer, withPTY bool) (string, string, int) {
	t.Helper()
	c := dialSSH(t, addr, signer)
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if withPTY {
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := sess.Wait(); err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

// openTUIShell dials the front door as signer and opens a shell (no PTY),
// returning stdout, stderr and the exit code.
func openTUIShell(t *testing.T, addr string, signer gossh.Signer) (string, string, int) {
	t.Helper()
	return runSSHShell(t, addr, signer, false)
}

// openTUIShellWithPTY dials the front door as signer, requests a PTY, and opens
// a shell, returning stdout, stderr and the exit code.
func openTUIShellWithPTY(t *testing.T, addr string, signer gossh.Signer) (string, string, int) {
	t.Helper()
	return runSSHShell(t, addr, signer, true)
}

// testSSHContext is a minimal ssh.Context supporting Lock/Unlock/SetValue/Value
// and cancellation for unit tests calling server handlers directly.
type testSSHContext struct {
	ssh.Context
	ctx    context.Context
	user   string
	mu     sync.Mutex
	values sync.Map
}

func newTestSSHContext(ctx context.Context, user string, pk ssh.PublicKey, conn *gossh.ServerConn) *testSSHContext {
	c := &testSSHContext{ctx: ctx, user: user}
	if pk != nil {
		c.values.Store(ssh.ContextKeyPublicKey, pk)
	}
	if conn != nil {
		c.values.Store(ssh.ContextKeyConn, conn)
	}
	return c
}

func (c *testSSHContext) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c *testSSHContext) Done() <-chan struct{}       { return c.ctx.Done() }
func (c *testSSHContext) Err() error                  { return c.ctx.Err() }
func (c *testSSHContext) User() string                { return c.user }
func (c *testSSHContext) Lock()                       { c.mu.Lock() }
func (c *testSSHContext) Unlock()                     { c.mu.Unlock() }
func (c *testSSHContext) SetValue(k, v any)           { c.values.Store(k, v) }
func (c *testSSHContext) Value(k any) any {
	if v, ok := c.values.Load(k); ok {
		return v
	}
	return c.ctx.Value(k)
}

// testSSHSession is a unified in-memory ssh.Session for direct handler tests
// (info, watch, install, sync, shell gate, diag, signal, expose).
type testSSHSession struct {
	ssh.Session
	ctx      ssh.Context
	pk       ssh.PublicKey
	cmd      []string
	pty      bool
	addr     net.Addr
	r        io.Reader
	w        io.Writer
	in       bytes.Buffer
	out      bytes.Buffer
	err      bytes.Buffer
	mu       sync.Mutex
	exitCode int
	exited   bool
	onWrite  func(string)
}

func (s *testSSHSession) Context() ssh.Context                    { return s.ctx }
func (s *testSSHSession) PublicKey() ssh.PublicKey                { return s.pk }
func (s *testSSHSession) Command() []string                       { return s.cmd }
func (s *testSSHSession) RemoteAddr() net.Addr                    { return s.addr }
func (s *testSSHSession) Pty() (ssh.Pty, <-chan ssh.Window, bool) { return ssh.Pty{}, nil, s.pty }
func (s *testSSHSession) Signals(chan<- ssh.Signal)               {}
func (s *testSSHSession) Stderr() io.ReadWriter                   { return &s.err }
func (s *testSSHSession) Close() error                            { return nil }

func (s *testSSHSession) Read(p []byte) (int, error) {
	if s.r != nil {
		return s.r.Read(p)
	}
	return s.in.Read(p)
}

func (s *testSSHSession) Write(p []byte) (int, error) {
	if s.w != nil {
		return s.w.Write(p)
	}
	s.mu.Lock()
	n, err := s.out.Write(p)
	cb := s.onWrite
	var cur string
	if cb != nil {
		cur = s.out.String()
	}
	s.mu.Unlock()
	if cb != nil {
		cb(cur)
	}
	return n, err
}

func (s *testSSHSession) Exit(code int) error {
	s.mu.Lock()
	s.exitCode = code
	s.exited = true
	s.mu.Unlock()
	return nil
}

func (s *testSSHSession) stdoutString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

// openNodeYamux starts a yamux client session on rw, opens the control stream,
// sends hello, and waits for the welcome response.
func openNodeYamux(t *testing.T, rw io.ReadWriteCloser, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	hello.Type = proto.TypeHello
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(rw, cfg)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(hello); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v)", w, err)
	}
	return sess, ctrl
}

// connectNodeTunnel runs a node tunnel for key on s's mesh with the given hello
// over an in-memory pipe and returns its yamux session and control connection,
// the welcome already read. The node registers a moment after the welcome.
func connectNodeTunnel(t *testing.T, s *Server, key string, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	a, b := net.Pipe()
	go func() { _ = s.Mesh.Serve(a, key, "") }()
	return openNodeYamux(t, b, hello)
}

// connectNodeHello runs a node tunnel for key on s's mesh with the given hello
// and waits for the welcome.
func connectNodeHello(t *testing.T, s *Server, key string, hello proto.Msg) {
	t.Helper()
	connectNodeTunnel(t, s, key, hello)
}

// connectFakeNode runs a node tunnel for key on s's mesh over an in-memory
// pipe with a default SSH-capable hello and returns the node's yamux session.
func connectFakeNode(t *testing.T, s *Server, key string) *yamux.Session {
	t.Helper()
	sess, _ := connectNodeTunnel(t, s, key, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
	return sess
}

// connectSSHNodeTunnel opens the node subsystem over an SSH client connection,
// starts yamux, sends hello, and waits for the welcome.
func connectSSHNodeTunnel(t *testing.T, cl *gossh.Client, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	ch, chReqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	go gossh.DiscardRequests(chReqs)
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{proto.Subsystem}))
	if err != nil || !ok {
		t.Fatalf("subsystem request = (%v, %v), want (true, nil)", ok, err)
	}
	if hello.Version == 0 {
		hello.Version = proto.Version
	}
	return openNodeYamux(t, ch, hello)
}
