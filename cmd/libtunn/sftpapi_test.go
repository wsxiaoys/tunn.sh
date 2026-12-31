package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link/dial"
)

// fakeSFTPSSHServer is an in-process golang.org/x/crypto/ssh server supporting
// both an echo PTY shell (to verify parent terminal isolation) and the "sftp"
// subsystem backed either by pkg/sftp.NewServer on rootDir or custom
// pkg/sftp.Handlers.
type fakeSFTPSSHServer struct {
	t           *testing.T
	hostSigner  ssh.Signer
	hostKeyLine string
	rootDir     string

	mu            sync.Mutex
	allowedKeys   map[string]bool
	handlers      *sftp.Handlers
	sftpOpenHook  func() bool // optional: blocks before accepting subsystem; return false to reject
	openSftpCount atomic.Int32
	closedSftp    atomic.Int32
	sftpClosedCh  chan struct{}
}

func newFakeSFTPSSHServer(t *testing.T, rootDir string, allowedPubKeys ...ssh.PublicKey) *fakeSFTPSSHServer {
	t.Helper()
	hostPEM, hostPubLine := testKeyPEM(t)
	hostSigner, err := ssh.ParsePrivateKey([]byte(hostPEM))
	if err != nil {
		t.Fatalf("parse host signer: %v", err)
	}
	allowed := make(map[string]bool, len(allowedPubKeys))
	for _, k := range allowedPubKeys {
		allowed[string(k.Marshal())] = true
	}
	return &fakeSFTPSSHServer{
		t:            t,
		hostSigner:   hostSigner,
		hostKeyLine:  hostPubLine,
		rootDir:      rootDir,
		allowedKeys:  allowed,
		sftpClosedCh: make(chan struct{}, 32),
	}
}

func (s *fakeSFTPSSHServer) dialPair() net.Conn {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.t.Fatalf("listen loopback: %v", err)
	}
	go func() {
		defer func() { _ = ln.Close() }()
		c2, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		s.serveConn(c2)
	}()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		s.t.Fatalf("dial loopback: %v", err)
	}
	return c1
}

func (s *fakeSFTPSSHServer) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			ok := s.allowedKeys[string(key.Marshal())]
			s.mu.Unlock()
			if !ok {
				return nil, errors.New("unauthorized public key")
			}
			return &ssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(s.hostSigner)

	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, chReqs)
	}
}

func (s *fakeSFTPSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "env", "pty-req", "window-change":
			_ = req.Reply(true, nil)
		case "shell":
			_ = req.Reply(true, nil)
			go func() {
				defer func() { _ = ch.Close() }()
				_, _ = io.Copy(ch, ch)
			}()
			return
		case "subsystem":
			var sub struct{ Name string }
			if ssh.Unmarshal(req.Payload, &sub) != nil || sub.Name != "sftp" {
				_ = req.Reply(false, nil)
				_ = ch.Close()
				return
			}
			s.mu.Lock()
			hook := s.sftpOpenHook
			handlers := s.handlers
			s.mu.Unlock()
			if hook != nil && !hook() {
				_ = req.Reply(false, nil)
				_ = ch.Close()
				return
			}
			_ = req.Reply(true, nil)
			s.openSftpCount.Add(1)
			go func() {
				defer func() {
					_ = ch.Close()
					s.closedSftp.Add(1)
					select {
					case s.sftpClosedCh <- struct{}{}:
					default:
					}
				}()
				if handlers != nil {
					srv := sftp.NewRequestServer(ch, *handlers)
					_ = srv.Serve()
					_ = srv.Close()
					return
				}
				srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(s.rootDir))
				if err != nil {
					return
				}
				_ = srv.Serve()
				_ = srv.Close()
			}()
			return
		default:
			_ = req.Reply(false, nil)
		}
	}
	_ = ch.Close()
}

func decodeSftpID(t *testing.T, reply map[string]any) uint64 {
	t.Helper()
	raw, ok := reply["sftp_id"].(float64)
	if !ok || raw <= 0 {
		t.Fatalf("expected positive sftp_id, got %v", reply)
	}
	return uint64(raw)
}

func decodeTransferID(t *testing.T, reply map[string]any) uint64 {
	t.Helper()
	raw, ok := reply["transfer_id"].(float64)
	if !ok || raw <= 0 {
		t.Fatalf("expected positive transfer_id, got %v", reply)
	}
	return uint64(raw)
}

func mustSftpJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal sftp request: %v", err)
	}
	return string(b)
}

func connectTestSFTPSession(t *testing.T, srv *fakeSFTPSSHServer, keyPEM, mode string) (uint64, *sshEventCollector, map[string]any) {
	t.Helper()
	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		return srv.dialPair(), nil
	}

	ev := newSSHEventCollector()
	id := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:      mode,
		Relay:     "127.0.0.1:2222",
		Target:    "workstation-a.tunn",
		KeySpec:   keyPEM,
		HostKeys:  []string{srv.hostKeyLine},
		TimeoutMs: 5000,
	}), ev.postBytes, ev.postString)))
	t.Cleanup(func() { sshClose(id) })
	ready := ev.waitForEventName(t, "ready", 3*time.Second)
	return id, ev, ready
}

// TestSFTPStandaloneModeAndCleanup verifies mode="sftp" automatically opens an
// initial sftp_id, emits {"event":"ready","sftp_id":K}, executes ops cleanly,
// and tears down the child sftp_id when the parent session closes.
func TestSFTPStandaloneModeAndCleanup(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	rootDir := t.TempDir()
	samplePath := filepath.Join(rootDir, "readme.txt")
	if err := os.WriteFile(samplePath, []byte("hello standalone sftp"), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))

	sessID, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	resolved := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "resolve", Path: "."})))
	if resolved["path"] == "" || resolved["error"] != nil {
		t.Fatalf("resolve(.) = %v", resolved)
	}

	readRep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "read", Path: samplePath})))
	rawB64, _ := readRep["data_b64"].(string)
	gotBytes, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil || string(gotBytes) != "hello standalone sftp" {
		t.Fatalf("read = %v (decoded=%q, err=%v)", readRep, string(gotBytes), err)
	}

	sshClose(sessID)

	select {
	case <-srv.sftpClosedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server SFTP subsystem close on parent sshClose")
	}

	closedRep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "resolve", Path: "."})))
	if closedRep["code"] != sshErrSessionClosed {
		t.Fatalf("op after parent close = %v, want code=%s", closedRep, sshErrSessionClosed)
	}
}

// TestSFTPSharedHandlesIndependentLifecycle verifies multiple independent
// sftp_id handles coexist on one live terminal session, closing one sftp_id
// leaves sibling sftp_id handles and the parent PTY completely healthy, and
// closing the parent terminal cleans up remaining child sftp_id handles.
func TestSFTPSharedHandlesIndependentLifecycle(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "shared.txt")
	if err := os.WriteFile(filePath, []byte("shared-ok"), 0o644); err != nil {
		t.Fatalf("write shared file: %v", err)
	}

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))

	sessID, termEv, _ := connectTestSFTPSession(t, srv, keyPEM, sshModeTerminal)

	sftp1 := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessID)))
	sftp2 := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessID)))
	if sftp1 == sftp2 {
		t.Fatalf("expected distinct sftp_ids, both were %d", sftp1)
	}
	defer sshSftpClose(sftp2)

	// Close sftp1 (and verify idempotency).
	sshSftpClose(sftp1)
	sshSftpClose(sftp1)

	select {
	case <-srv.sftpClosedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sftp1 close on server")
	}

	// sftp1 is closed.
	r1 := decodeReply(t, sshSftpOp(sftp1, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: filePath})))
	if r1["code"] != sshErrSessionClosed {
		t.Fatalf("closed sftp1 op = %v, want code=%s", r1, sshErrSessionClosed)
	}

	// Sibling sftp2 remains completely healthy.
	r2 := decodeReply(t, sshSftpOp(sftp2, mustSftpJSON(t, sshSftpOpRequest{Op: "read", Path: filePath})))
	decoded, err := base64.StdEncoding.DecodeString(r2["data_b64"].(string))
	if err != nil || string(decoded) != "shared-ok" {
		t.Fatalf("sibling sftp2 read = %v, decoded=%q, err=%v", r2, string(decoded), err)
	}

	// Parent terminal PTY remains completely healthy.
	if rc := sshWrite(sessID, []byte("still-alive\n")); rc != 0 {
		t.Fatalf("sshWrite on parent terminal = %d, want 0", rc)
	}
	termEv.waitFor(t, 2*time.Second, func(_ []sshTestEvent) bool {
		return bytes.Contains([]byte(termEv.allStdout()), []byte("still-alive\n"))
	})

	// Closing parent session automatically tears down sftp2.
	sshClose(sessID)
	select {
	case <-srv.sftpClosedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sftp2 close on parent sshClose")
	}
	r2Closed := decodeReply(t, sshSftpOp(sftp2, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: filePath})))
	if r2Closed["code"] != sshErrSessionClosed {
		t.Fatalf("sftp2 after parent close = %v, want code=%s", r2Closed, sshErrSessionClosed)
	}
}

// TestSFTPOpsFullMatrix verifies list, stat (including symlinks & missing),
// resolve, read (including max_bytes), mkdir, rename, delete (file & dir),
// and invalid request handling.
func TestSFTPOpsFullMatrix(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	rootDir := t.TempDir()
	// Canonicalize rootDir before passing it to pkg/sftp.WithServerWorkingDirectory:
	// pkg/sftp's SSH_FXP_REALPATH handler cleans lexical paths without resolving
	// symlinks, so on macOS (/var -> /private/var) an uncanonicalized t.TempDir()
	// would make resolve(".") return /var/... instead of /private/var/....
	if resolved, err := filepath.EvalSymlinks(rootDir); err == nil {
		rootDir = resolved
	}

	subDir := filepath.Join(rootDir, "dirA")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("mkdir dirA: %v", err)
	}
	helloPath := filepath.Join(rootDir, "hello.txt")
	if err := os.WriteFile(helloPath, []byte("0123456789"), 0o640); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if err := os.Chmod(helloPath, 0o640); err != nil {
		t.Fatalf("chmod hello.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "Zeta.txt"), []byte("z"), 0o644); err != nil {
		t.Fatalf("write Zeta.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "alpha.txt"), []byte("a"), 0o644); err != nil {
		t.Fatalf("write alpha.txt: %v", err)
	}
	linkFile := filepath.Join(rootDir, "link_file")
	if err := os.Symlink(helloPath, linkFile); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	linkDir := filepath.Join(rootDir, "link_dir")
	if err := os.Symlink(subDir, linkDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	brokenLink := filepath.Join(rootDir, "broken_link")
	if err := os.Symlink(filepath.Join(rootDir, "does_not_exist"), brokenLink); err != nil {
		t.Fatalf("symlink broken: %v", err)
	}

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))
	_, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	// 1. list: omits . and .., directories first, then case-insensitive alphabetical.
	var listRep sshSftpListReply
	if err := json.Unmarshal([]byte(sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "list", Path: rootDir}))), &listRep); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	wantNames := []string{"dirA", "alpha.txt", "broken_link", "hello.txt", "link_dir", "link_file", "Zeta.txt"}
	if len(listRep.Entries) != len(wantNames) {
		t.Fatalf("list entries = %+v, want %d entries", listRep.Entries, len(wantNames))
	}
	byName := make(map[string]sshSftpEntry, len(listRep.Entries))
	for i, e := range listRep.Entries {
		if e.Name != wantNames[i] {
			t.Fatalf("list[%d].Name = %q, want %q (all=%+v)", i, e.Name, wantNames[i], listRep.Entries)
		}
		if e.Path != sftpJoinPath(rootDir, e.Name) {
			t.Fatalf("list[%d].Path = %q, want %q", i, e.Path, sftpJoinPath(rootDir, e.Name))
		}
		byName[e.Name] = e
	}
	if byName["dirA"].Kind != "directory" {
		t.Fatalf("dirA.Kind = %q, want directory", byName["dirA"].Kind)
	}
	if byName["hello.txt"].Kind != "file" || byName["hello.txt"].Size != 10 {
		t.Fatalf("hello.txt = %+v", byName["hello.txt"])
	}
	if byName["hello.txt"].ModifiedMs == nil || *byName["hello.txt"].ModifiedMs <= 0 {
		t.Fatalf("hello.txt.ModifiedMs = %v, want > 0", byName["hello.txt"].ModifiedMs)
	}
	if byName["hello.txt"].Permissions == nil || *byName["hello.txt"].Permissions != 0o640 {
		t.Fatalf("hello.txt.Permissions = %v, want 0640", byName["hello.txt"].Permissions)
	}
	if byName["link_file"].Kind != "symlink" || byName["link_dir"].Kind != "symlink" || byName["broken_link"].Kind != "symlink" {
		t.Fatalf("symlink list kinds = file:%s dir:%s broken:%s", byName["link_file"].Kind, byName["link_dir"].Kind, byName["broken_link"].Kind)
	}

	// 2. stat: follows symlinks, reports no_such_file on broken symlink / missing path.
	var statFile sshSftpStatReply
	if err := json.Unmarshal([]byte(sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: linkFile}))), &statFile); err != nil {
		t.Fatalf("unmarshal stat linkFile: %v", err)
	}
	if statFile.Entry.Kind != "file" || statFile.Entry.Size != 10 || statFile.Entry.Name != "link_file" || statFile.Entry.Path != linkFile {
		t.Fatalf("stat(linkFile) = %+v", statFile.Entry)
	}
	var statDir sshSftpStatReply
	if err := json.Unmarshal([]byte(sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: linkDir}))), &statDir); err != nil {
		t.Fatalf("unmarshal stat linkDir: %v", err)
	}
	if statDir.Entry.Kind != "directory" {
		t.Fatalf("stat(linkDir) = %+v, want directory", statDir.Entry)
	}
	brokenStat := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: brokenLink})))
	if brokenStat["code"] != sftpErrNoSuchFile {
		t.Fatalf("stat(brokenLink) = %v, want code=%s", brokenStat, sftpErrNoSuchFile)
	}
	missingStat := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: filepath.Join(rootDir, "nope")})))
	if missingStat["code"] != sftpErrNoSuchFile {
		t.Fatalf("stat(missing) = %v, want code=%s", missingStat, sftpErrNoSuchFile)
	}

	// 3. resolve
	resRep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "resolve", Path: "."})))
	if resRep["path"] != rootDir {
		t.Fatalf("resolve(.) = %v, want %q", resRep, rootDir)
	}

	// 4. read with exact max_bytes and exceeded max_bytes
	okRead := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "read", Path: helloPath, MaxBytes: 10})))
	b, err := base64.StdEncoding.DecodeString(okRead["data_b64"].(string))
	if err != nil || string(b) != "0123456789" {
		t.Fatalf("read(max=10) = %v (%q, %v)", okRead, string(b), err)
	}
	tooBigRead := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "read", Path: helloPath, MaxBytes: 9})))
	if tooBigRead["code"] != sftpErrTooLarge {
		t.Fatalf("read(max=9) = %v, want code=%s", tooBigRead, sftpErrTooLarge)
	}

	// 5. mkdir, rename, delete (file and dir)
	newDir := filepath.Join(rootDir, "created_dir")
	if rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "mkdir", Path: newDir}))); rep["ok"] != true {
		t.Fatalf("mkdir = %v", rep)
	}
	renamedPath := filepath.Join(newDir, "moved.txt")
	if rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "rename", From: helloPath, To: renamedPath}))); rep["ok"] != true {
		t.Fatalf("rename = %v", rep)
	}
	if rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: helloPath}))); rep["code"] != sftpErrNoSuchFile {
		t.Fatalf("stat after rename = %v, want no_such_file", rep)
	}
	if rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "delete", Path: renamedPath, IsDir: false}))); rep["ok"] != true {
		t.Fatalf("delete file = %v", rep)
	}
	if rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "delete", Path: newDir, IsDir: true}))); rep["ok"] != true {
		t.Fatalf("delete dir = %v", rep)
	}
	if rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: newDir}))); rep["code"] != sftpErrNoSuchFile {
		t.Fatalf("stat after rmdir = %v, want no_such_file", rep)
	}

	// 6. Invalid request validation
	for name, opJSON := range map[string]string{
		"empty":        "",
		"bad_json":     "{",
		"unknown_op":   `{"op":"chmod","path":"/tmp"}`,
		"empty_path":   `{"op":"stat","path":""}`,
		"rename_no_to": `{"op":"rename","from":"/a"}`,
		"neg_max":      `{"op":"read","path":"/a","max_bytes":-1}`,
	} {
		rep := decodeReply(t, sshSftpOp(sftpID, opJSON))
		if rep["code"] != sshErrInvalidRequest {
			t.Errorf("invalid case %s = %v, want code=%s", name, rep, sshErrInvalidRequest)
		}
	}
	if rep := decodeReply(t, sshSftpOpen(0)); rep["code"] != sshErrInvalidRequest {
		t.Fatalf("sshSftpOpen(0) = %v, want invalid_request", rep)
	}
	if rep := decodeReply(t, sshSftpOpen(999999)); rep["code"] != sshErrSessionClosed {
		t.Fatalf("sshSftpOpen(999999) = %v, want session_closed", rep)
	}
}

// customSFTPHandler implements pkg/sftp's FileReader, FileWriter, and
// FileLister interfaces so tests can simulate exact SFTP FX error codes,
// lying Stat sizes, and deterministic mid-transfer cancellation.
type customSFTPHandler struct {
	statFn  func(path string) (os.FileInfo, error)
	listFn  func(path string) ([]os.FileInfo, error)
	readFn  func(path string) (io.ReaderAt, error)
	writeFn func(path string) (io.WriterAt, error)
}

type staticFileInfo struct {
	name string
	size int64
	mode os.FileMode
}

func (f staticFileInfo) Name() string       { return f.name }
func (f staticFileInfo) Size() int64        { return f.size }
func (f staticFileInfo) Mode() os.FileMode  { return f.mode }
func (f staticFileInfo) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (f staticFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f staticFileInfo) Sys() any           { return nil }

type listerAt []os.FileInfo

func (l listerAt) ListAt(ls []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(ls, l[offset:])
	if offset+int64(n) >= int64(len(l)) {
		return n, io.EOF
	}
	return n, nil
}

func (h *customSFTPHandler) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if r.Method == "List" && h.listFn != nil {
		infos, err := h.listFn(r.Filepath)
		if err != nil {
			return nil, err
		}
		return listerAt(infos), nil
	}
	if h.statFn != nil {
		fi, err := h.statFn(r.Filepath)
		if err != nil {
			return nil, err
		}
		return listerAt{fi}, nil
	}
	return nil, sftp.ErrSSHFxNoSuchFile
}

func (h *customSFTPHandler) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	if h.readFn != nil {
		return h.readFn(r.Filepath)
	}
	return nil, sftp.ErrSSHFxNoSuchFile
}

func (h *customSFTPHandler) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if h.writeFn != nil {
		return h.writeFn(r.Filepath)
	}
	return nil, sftp.ErrSSHFxPermissionDenied
}

func (h *customSFTPHandler) Filecmd(_ *sftp.Request) error {
	return sftp.ErrSSHFxOpUnsupported
}

// TestSFTPErrorCodeMapping verifies stat maps SFTP no_such_file,
// permission_denied, and sftp_failure deterministically.
func TestSFTPErrorCodeMapping(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		statFn: func(p string) (os.FileInfo, error) {
			switch p {
			case "/missing":
				return nil, sftp.ErrSSHFxNoSuchFile
			case "/secret":
				return nil, sftp.ErrSSHFxPermissionDenied
			case "/broken":
				return nil, sftp.ErrSSHFxFailure
			default:
				return staticFileInfo{name: sftpBaseName(p), size: 42, mode: 0o644}, nil
			}
		},
	}
	srv.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}

	_, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	cases := map[string]string{
		"/missing": sftpErrNoSuchFile,
		"/secret":  sftpErrPermissionDenied,
		"/broken":  sftpErrFailure,
	}
	for path, wantCode := range cases {
		rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "stat", Path: path})))
		if rep["code"] != wantCode {
			t.Errorf("stat(%s) = %v, want code=%s", path, rep, wantCode)
		}
	}
}

type slowReaderAt struct {
	data         []byte
	chunkStarted chan struct{}
	once         sync.Once
	delayAfter   int64
	delay        time.Duration
}

func (r *slowReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	if off >= r.delayAfter {
		r.once.Do(func() {
			if r.chunkStarted != nil {
				close(r.chunkStarted)
			}
		})
		if r.delay > 0 {
			time.Sleep(r.delay)
		}
	}
	n := copy(p, r.data[off:])
	if off+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

type slowWriterAt struct {
	chunkReceived chan struct{}
	once          sync.Once
	delay         time.Duration
	mu            sync.Mutex
	written       int64
}

func (w *slowWriterAt) WriteAt(p []byte, off int64) (int, error) {
	w.mu.Lock()
	if end := off + int64(len(p)); end > w.written {
		w.written = end
	}
	w.mu.Unlock()
	w.once.Do(func() {
		if w.chunkReceived != nil {
			close(w.chunkReceived)
		}
	})
	if w.delay > 0 {
		time.Sleep(w.delay)
	}
	return len(p), nil
}

// TestSFTPDownloadToFileStreamingMaxBytesAndCancel verifies download_to_file
// happy streaming, upfront Stat max_bytes enforcement, streaming overflow
// enforcement with partial-file cleanup, and mid-transfer cancellation with
// partial-file cleanup before the terminal error event.
func TestSFTPDownloadToFileStreamingMaxBytesAndCancel(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	rootDir := t.TempDir()
	localDir := t.TempDir()

	payload := bytes.Repeat([]byte("abcdefghij"), 20*1024) // 200 KiB
	remoteFile := filepath.Join(rootDir, "payload.bin")
	if err := os.WriteFile(remoteFile, payload, 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))
	_, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	// 1. Happy streaming download into nested non-existent directory.
	dlDest := filepath.Join(localDir, "nested", "dir", "payload.bin")
	dlEv := newSSHEventCollector()
	txID := decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpID, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "download_to_file",
		RemotePath: remoteFile,
		LocalPath:  dlDest,
	}), dlEv.postString)))
	if txID == 0 {
		t.Fatal("expected non-zero transfer_id")
	}
	doneEv := dlEv.waitForEventName(t, "done", 5*time.Second)
	if int64(doneEv["bytes"].(float64)) != int64(len(payload)) {
		t.Fatalf("done event = %v, want bytes=%d", doneEv, len(payload))
	}
	gotDisk, err := os.ReadFile(dlDest)
	if err != nil || !bytes.Equal(gotDisk, payload) {
		t.Fatalf("downloaded file mismatch: len=%d err=%v", len(gotDisk), err)
	}
	// Verify at least one progress event reached final byte count with total.
	var sawFinalProgress bool
	for _, ev := range dlEv.snapshot() {
		var m map[string]any
		if json.Unmarshal([]byte(ev.msg), &m) == nil && m["event"] == "progress" {
			if int64(m["bytes"].(float64)) == int64(len(payload)) &&
				int64(m["total"].(float64)) == int64(len(payload)) {
				sawFinalProgress = true
			}
		}
	}
	if !sawFinalProgress {
		t.Fatalf("expected final progress event with bytes=%d total=%d, saw %+v", len(payload), len(payload), dlEv.snapshot())
	}

	// 2. Upfront Stat max_bytes rejection (does not create local file).
	upfrontDest := filepath.Join(localDir, "upfront_too_large.bin")
	upfrontEv := newSSHEventCollector()
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpID, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "download_to_file",
		RemotePath: remoteFile,
		LocalPath:  upfrontDest,
		MaxBytes:   100 * 1024,
	}), upfrontEv.postString)))
	errEv := upfrontEv.waitForEventName(t, "error", 5*time.Second)
	if errEv["code"] != sftpErrTooLarge {
		t.Fatalf("upfront max_bytes error = %v, want code=%s", errEv, sftpErrTooLarge)
	}
	if int64(errEv["bytes_read"].(float64)) != int64(len(payload)) || int64(errEv["max_bytes"].(float64)) != 100*1024 {
		t.Fatalf("upfront max_bytes counts = %v", errEv)
	}
	if _, err := os.Stat(upfrontDest); !os.IsNotExist(err) {
		t.Fatalf("expected no local file on upfront too_large, stat err=%v", err)
	}

	// 3. Streaming overflow (server lies about Stat size: claims 100 bytes, streams 200 KiB)
	//    + mid-transfer cancel with partial file cleanup before terminal error event.
	chunk1Started := make(chan struct{})
	srvCustom := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		statFn: func(p string) (os.FileInfo, error) {
			switch p {
			case "/lying.bin":
				return staticFileInfo{name: "lying.bin", size: 100, mode: 0o644}, nil
			case "/slow.bin":
				return staticFileInfo{name: "slow.bin", size: int64(len(payload)), mode: 0o644}, nil
			default:
				return nil, sftp.ErrSSHFxNoSuchFile
			}
		},
		readFn: func(p string) (io.ReaderAt, error) {
			switch p {
			case "/lying.bin":
				return bytes.NewReader(payload), nil
			case "/slow.bin":
				return &slowReaderAt{
					data:         payload,
					chunkStarted: chunk1Started,
					delayAfter:   64 * 1024,
					delay:        40 * time.Millisecond,
				}, nil
			default:
				return nil, sftp.ErrSSHFxNoSuchFile
			}
		},
	}
	srvCustom.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}
	_, _, readyCustom := connectTestSFTPSession(t, srvCustom, keyPEM, sshModeSFTP)
	sftpCustom := decodeSftpID(t, readyCustom)

	// 3a. Streaming overflow deletes partial file BEFORE emitting error event.
	lyingDest := filepath.Join(localDir, "lying_partial.bin")
	var partialExistedOnError atomic.Bool
	lyingDone := make(chan map[string]any, 1)
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpCustom, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "download_to_file",
		RemotePath: "/lying.bin",
		LocalPath:  lyingDest,
		MaxBytes:   80 * 1024,
	}), func(msg string) bool {
		var m map[string]any
		if json.Unmarshal([]byte(msg), &m) == nil && m["event"] == "error" {
			if _, statErr := os.Stat(lyingDest); !os.IsNotExist(statErr) {
				partialExistedOnError.Store(true)
			}
			lyingDone <- m
		}
		return true
	})))
	select {
	case m := <-lyingDone:
		if m["code"] != sftpErrTooLarge {
			t.Fatalf("streaming overflow error = %v, want code=%s", m, sftpErrTooLarge)
		}
		if int64(m["bytes_read"].(float64)) <= 80*1024 || int64(m["max_bytes"].(float64)) != 80*1024 {
			t.Fatalf("streaming overflow counts = %v", m)
		}
		if partialExistedOnError.Load() {
			t.Fatal("partial local file still existed when terminal too_large event was emitted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for streaming overflow error event")
	}

	// 3b. Mid-download cancellation deletes partial file BEFORE emitting cancelled event.
	cancelDest := filepath.Join(localDir, "cancel_partial.bin")
	var cancelPartialExisted atomic.Bool
	cancelDone := make(chan map[string]any, 1)
	cancelTxID := decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpCustom, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "download_to_file",
		RemotePath: "/slow.bin",
		LocalPath:  cancelDest,
	}), func(msg string) bool {
		var m map[string]any
		if json.Unmarshal([]byte(msg), &m) == nil && m["event"] == "error" {
			if _, statErr := os.Stat(cancelDest); !os.IsNotExist(statErr) {
				cancelPartialExisted.Store(true)
			}
			cancelDone <- m
		}
		return true
	})))
	select {
	case <-chunk1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow download first chunk")
	}
	sshSftpCancel(cancelTxID)
	sshSftpCancel(cancelTxID) // idempotent

	select {
	case m := <-cancelDone:
		if m["code"] != sshErrCancelled {
			t.Fatalf("cancelled download event = %v, want code=%s", m, sshErrCancelled)
		}
		if cancelPartialExisted.Load() {
			t.Fatal("partial local file still existed when terminal cancelled event was emitted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled download error event")
	}
}

// TestSFTPUploadFromFileStreamingAndCancel verifies upload_from_file happy
// streaming with progress, mid-upload cancellation via tunn_ssh_sftp_cancel,
// sftp_close teardown of in-flight upload, and missing local file io_error.
func TestSFTPUploadFromFileStreamingAndCancel(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	rootDir := t.TempDir()
	localDir := t.TempDir()

	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 12*1024) // 192 KiB
	localSrc := filepath.Join(localDir, "upload.bin")
	if err := os.WriteFile(localSrc, payload, 0o600); err != nil {
		t.Fatalf("write local upload source: %v", err)
	}

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))
	_, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	// 1. Happy streaming upload.
	remoteDest := filepath.Join(rootDir, "uploaded.bin")
	upEv := newSSHEventCollector()
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpID, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "upload_from_file",
		RemotePath: remoteDest,
		LocalPath:  localSrc,
	}), upEv.postString)))
	doneEv := upEv.waitForEventName(t, "done", 5*time.Second)
	if int64(doneEv["bytes"].(float64)) != int64(len(payload)) {
		t.Fatalf("upload done = %v, want bytes=%d", doneEv, len(payload))
	}
	gotRemote, err := os.ReadFile(remoteDest)
	if err != nil || !bytes.Equal(gotRemote, payload) {
		t.Fatalf("uploaded remote file mismatch: len=%d err=%v", len(gotRemote), err)
	}
	var sawProgress bool
	for _, ev := range upEv.snapshot() {
		var m map[string]any
		if json.Unmarshal([]byte(ev.msg), &m) == nil && m["event"] == "progress" {
			if int64(m["bytes"].(float64)) == int64(len(payload)) &&
				int64(m["total"].(float64)) == int64(len(payload)) {
				sawProgress = true
			}
		}
	}
	if !sawProgress {
		t.Fatalf("expected final upload progress event, saw %+v", upEv.snapshot())
	}

	// 2. Missing local file emits io_error.
	missingEv := newSSHEventCollector()
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpID, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "upload_from_file",
		RemotePath: filepath.Join(rootDir, "never.bin"),
		LocalPath:  filepath.Join(localDir, "does_not_exist.bin"),
	}), missingEv.postString)))
	missingErr := missingEv.waitForEventName(t, "error", 3*time.Second)
	if missingErr["code"] != sftpErrIOError {
		t.Fatalf("missing local file upload = %v, want code=%s", missingErr, sftpErrIOError)
	}

	// 3. Mid-upload cancel + sftp_close teardown against slow writer server.
	largeLocal := filepath.Join(localDir, "large_upload.bin")
	if err := os.WriteFile(largeLocal, bytes.Repeat([]byte("X"), 512*1024), 0o600); err != nil {
		t.Fatalf("write large upload source: %v", err)
	}

	srvSlow := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	chunkRecvCancel := make(chan struct{})
	chunkRecvClose := make(chan struct{})
	handler := &customSFTPHandler{
		writeFn: func(p string) (io.WriterAt, error) {
			if p == "/cancel.bin" {
				return &slowWriterAt{chunkReceived: chunkRecvCancel, delay: 40 * time.Millisecond}, nil
			}
			return &slowWriterAt{chunkReceived: chunkRecvClose, delay: 40 * time.Millisecond}, nil
		},
	}
	srvSlow.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}
	sessSlow, _, _ := connectTestSFTPSession(t, srvSlow, keyPEM, sshModeTerminal)
	sftpCancelH := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessSlow)))
	defer sshSftpClose(sftpCancelH)

	cancelEv := newSSHEventCollector()
	cancelTx := decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpCancelH, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "upload_from_file",
		RemotePath: "/cancel.bin",
		LocalPath:  largeLocal,
	}), cancelEv.postString)))
	select {
	case <-chunkRecvCancel:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow upload first chunk")
	}
	sshSftpCancel(cancelTx)
	cancelErr := cancelEv.waitForEventName(t, "error", 5*time.Second)
	if cancelErr["code"] != sshErrCancelled {
		t.Fatalf("cancelled upload = %v, want code=%s", cancelErr, sshErrCancelled)
	}

	// Closing an sftp_id cancels its in-flight upload with session_closed
	// while leaving sibling sftpCancelH intact.
	sftpCloseH := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessSlow)))
	closeEv := newSSHEventCollector()
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpCloseH, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "upload_from_file",
		RemotePath: "/close.bin",
		LocalPath:  largeLocal,
	}), closeEv.postString)))
	select {
	case <-chunkRecvClose:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for close-test upload first chunk")
	}
	sshSftpClose(sftpCloseH)
	closeErr := closeEv.waitForEventName(t, "error", 5*time.Second)
	if closeErr["code"] != sshErrSessionClosed {
		t.Fatalf("sftp_close during upload = %v, want code=%s", closeErr, sshErrSessionClosed)
	}
}

// TestSFTPOpenTimeoutAbandonmentGuard verifies that when opening an SFTP
// subsystem stalls past sshSftpOpenTimeout, sshSftpOpen returns code="timeout"
// promptly and the abandonment guard closes the late *sftp.Client without
// leaking a subsystem channel or disrupting the parent terminal session.
func TestSFTPOpenTimeoutAbandonmentGuard(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	origTimeout := sshSftpOpenTimeout
	sshSftpOpenTimeout = 80 * time.Millisecond
	t.Cleanup(func() { sshSftpOpenTimeout = origTimeout })

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	releaseOpen := make(chan struct{})
	srv.sftpOpenHook = func() bool {
		<-releaseOpen
		return true
	}

	sessID, termEv, _ := connectTestSFTPSession(t, srv, keyPEM, sshModeTerminal)

	rep := decodeReply(t, sshSftpOpen(sessID))
	if rep["code"] != sshErrTimeout {
		t.Fatalf("stalled sshSftpOpen = %v, want code=%s", rep, sshErrTimeout)
	}

	// Release the stalled subsystem accept and verify the abandonment guard
	// closes the orphaned *sftp.Client promptly.
	close(releaseOpen)
	select {
	case <-srv.sftpClosedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("orphaned SFTP channel was not closed by abandonment guard (open=%d closed=%d)",
			srv.openSftpCount.Load(), srv.closedSftp.Load())
	}

	// Parent terminal session must remain healthy after SFTP open timeout.
	if rc := sshWrite(sessID, []byte("after-timeout\n")); rc != 0 {
		t.Fatalf("sshWrite after sftp open timeout = %d, want 0", rc)
	}
	termEv.waitFor(t, 2*time.Second, func(_ []sshTestEvent) bool {
		return bytes.Contains([]byte(termEv.allStdout()), []byte("after-timeout\n"))
	})
}

// TestSFTPEdgeCases verifies empty directory listing returns [] (not null),
// 0xFFF special permission bits (setuid/setgid/sticky) are preserved from
// sftp.FileStat.Mode, 0-byte downloads/uploads emit final progress + done,
// and sshSftpOpen rejects probe-mode sessions with invalid_request.
func TestSFTPEdgeCases(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	// 1. 0xFFF special mode bits preserved from *sftp.FileStat.
	fi := staticFileInfoWithSys{
		staticFileInfo: staticFileInfo{name: "suid", size: 0, mode: 0o755 | os.ModeSetuid | os.ModeSticky},
		sys:            &sftp.FileStat{Size: 0, Mode: 0o105755, Mtime: 1700000000},
	}
	entry := sftpEntryFromFileInfo("suid", "/usr/bin/suid", fi)
	if entry.Permissions == nil || *entry.Permissions != 0o5755 {
		t.Fatalf("permissions = %v, want 05755", entry.Permissions)
	}

	rootDir := t.TempDir()
	emptyDir := filepath.Join(rootDir, "empty")
	if err := os.Mkdir(emptyDir, 0o755); err != nil {
		t.Fatalf("mkdir empty: %v", err)
	}
	emptyFile := filepath.Join(rootDir, "zero.bin")
	if err := os.WriteFile(emptyFile, nil, 0o644); err != nil {
		t.Fatalf("write zero.bin: %v", err)
	}

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))
	_, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	// 2. Empty directory serializes {"entries":[]}.
	rawList := sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "list", Path: emptyDir}))
	if rawList != `{"entries":[]}` {
		t.Fatalf("empty dir list = %s, want {\"entries\":[]}", rawList)
	}

	// 3. 0-byte download and upload emit progress(0, 0) + done(0).
	localDir := t.TempDir()
	dlZero := filepath.Join(localDir, "dl_zero.bin")
	dlEv := newSSHEventCollector()
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpID, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "download_to_file",
		RemotePath: emptyFile,
		LocalPath:  dlZero,
	}), dlEv.postString)))
	doneDL := dlEv.waitForEventName(t, "done", 3*time.Second)
	if int64(doneDL["bytes"].(float64)) != 0 {
		t.Fatalf("zero download done = %v", doneDL)
	}
	dlEv.waitForEventName(t, "progress", 1*time.Second)

	upZero := filepath.Join(rootDir, "up_zero.bin")
	upEv := newSSHEventCollector()
	_ = decodeTransferID(t, decodeReply(t, sshSftpTransfer(sftpID, mustSftpJSON(t, sshSftpTransferRequest{
		Op:         "upload_from_file",
		RemotePath: upZero,
		LocalPath:  dlZero,
	}), upEv.postString)))
	doneUP := upEv.waitForEventName(t, "done", 3*time.Second)
	if int64(doneUP["bytes"].(float64)) != 0 {
		t.Fatalf("zero upload done = %v", doneUP)
	}
	upEv.waitForEventName(t, "progress", 1*time.Second)

	// 4. Probe session rejects sshSftpOpen with invalid_request.
	origDial := sshDialTransport
	t.Cleanup(func() { sshDialTransport = origDial })
	sshDialTransport = func(_ context.Context, _ dial.Config) (net.Conn, error) {
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		return c1, nil
	}
	probeEv := newSSHEventCollector()
	probeID := decodeSSHID(t, decodeReply(t, sshConnect(mustSSHConnectReq(t, sshConnectRequest{
		Mode:    sshModeProbe,
		Relay:   "127.0.0.1:2222",
		Target:  "workstation-a.tunn",
		KeySpec: keyPEM,
	}), probeEv.postBytes, probeEv.postString)))
	defer sshClose(probeID)
	probeEv.waitForEventName(t, "ready", 2*time.Second)
	probeRep := decodeReply(t, sshSftpOpen(probeID))
	if probeRep["code"] != sshErrSessionClosed && probeRep["code"] != sshErrInvalidRequest {
		t.Fatalf("sshSftpOpen(probe) = %v, want invalid_request or session_closed", probeRep)
	}
}

type staticFileInfoWithSys struct {
	staticFileInfo
	sys any
}

func (f staticFileInfoWithSys) Sys() any { return f.sys }

type slowClosingReaderAt struct {
	data       []byte
	chunkDelay time.Duration
	reads      atomic.Int32
	closedCh   chan struct{}
	closeOnce  sync.Once
}

func (r *slowClosingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	count := r.reads.Add(1)
	if count > 1 && r.chunkDelay > 0 {
		time.Sleep(r.chunkDelay)
	}
	n := copy(p, r.data[off:])
	if off+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

func (r *slowClosingReaderAt) Close() error {
	r.closeOnce.Do(func() {
		if r.closedCh != nil {
			close(r.closedCh)
		}
	})
	return nil
}

// TestSFTPOpTimeoutAndSharedTerminalIsolation verifies that sshSftpOp enforces
// both explicit timeout_ms and default timeouts, rejects negative timeout_ms,
// returns code="timeout" promptly, and leaves the parent terminal session
// completely healthy.
func TestSFTPOpTimeoutAndSharedTerminalIsolation(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)

	statStarted := make(chan struct{}, 8)
	releaseStat := make(chan struct{})
	t.Cleanup(func() { close(releaseStat) })

	srv := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		statFn: func(p string) (os.FileInfo, error) {
			if p == "/hung" {
				select {
				case statStarted <- struct{}{}:
				default:
				}
				<-releaseStat
				return staticFileInfo{name: "hung", size: 1, mode: 0o644}, nil
			}
			return staticFileInfo{name: sftpBaseName(p), size: 7, mode: 0o644}, nil
		},
	}
	srv.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}

	sessID, termEv, _ := connectTestSFTPSession(t, srv, keyPEM, sshModeTerminal)
	sftpID := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessID)))
	defer sshSftpClose(sftpID)

	// Negative timeout_ms fails validation synchronously.
	badRep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{
		Op:        "stat",
		Path:      "/ok",
		TimeoutMs: -5,
	})))
	if badRep["code"] != sshErrInvalidRequest {
		t.Fatalf("negative timeout_ms = %v, want code=%s", badRep, sshErrInvalidRequest)
	}

	// Explicit timeout_ms bounds a hung stat op.
	start := time.Now()
	rep := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{
		Op:        "stat",
		Path:      "/hung",
		TimeoutMs: 80,
	})))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("hung sshSftpOp took %v, want prompt ~80ms timeout", elapsed)
	}
	if rep["code"] != sshErrTimeout {
		t.Fatalf("hung sshSftpOp = %v, want code=%s", rep, sshErrTimeout)
	}
	select {
	case <-statStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("server never observed /hung stat request")
	}

	// Default timeout also bounds ops when timeout_ms is omitted.
	origDefault := sshSftpOpDefaultTimeout
	sshSftpOpDefaultTimeout = 80 * time.Millisecond
	t.Cleanup(func() { sshSftpOpDefaultTimeout = origDefault })

	start = time.Now()
	repDefault := decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{
		Op:   "stat",
		Path: "/hung",
	})))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("default-timeout sshSftpOp took %v, want prompt ~80ms timeout", elapsed)
	}
	if repDefault["code"] != sshErrTimeout {
		t.Fatalf("default-timeout sshSftpOp = %v, want code=%s", repDefault, sshErrTimeout)
	}

	// Parent terminal PTY remains completely healthy after SFTP op timeouts.
	if rc := sshWrite(sessID, []byte("terminal-healthy-after-op-timeout\n")); rc != 0 {
		t.Fatalf("sshWrite on parent terminal = %d, want 0", rc)
	}
	termEv.waitFor(t, 2*time.Second, func(_ []sshTestEvent) bool {
		return bytes.Contains([]byte(termEv.allStdout()), []byte("terminal-healthy-after-op-timeout\n"))
	})
}

// TestSFTPOpCloseUnblocksInFlight verifies that sshSftpClose immediately
// unblocks an in-flight sshSftpOp via h.ctx.Done() with code="session_closed"
// well before its timeout_ms expires.
func TestSFTPOpCloseUnblocksInFlight(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)

	statStarted := make(chan struct{}, 1)
	releaseStat := make(chan struct{})
	t.Cleanup(func() { close(releaseStat) })

	srv := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		statFn: func(p string) (os.FileInfo, error) {
			select {
			case statStarted <- struct{}{}:
			default:
			}
			<-releaseStat
			return staticFileInfo{name: sftpBaseName(p), size: 1, mode: 0o644}, nil
		},
	}
	srv.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}

	sessID, _, _ := connectTestSFTPSession(t, srv, keyPEM, sshModeTerminal)
	sftpID := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessID)))

	resCh := make(chan map[string]any, 1)
	go func() {
		resCh <- decodeReply(t, sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{
			Op:        "stat",
			Path:      "/hung",
			TimeoutMs: 15000,
		})))
	}()

	select {
	case <-statStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server to receive stat op")
	}

	start := time.Now()
	sshSftpClose(sftpID)

	select {
	case rep := <-resCh:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("sshSftpOp took %v to unblock after sshSftpClose", elapsed)
		}
		if rep["code"] != sshErrSessionClosed {
			t.Fatalf("in-flight sshSftpOp after sshSftpClose = %v, want code=%s", rep, sshErrSessionClosed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sshSftpOp to unblock on sshSftpClose")
	}
}

// TestSFTPOpReadChunkedTimeoutClosesFile verifies chunked op=="read" handles
// multi-chunk files normally, aborts promptly on timeout without reading the
// entire file into memory, and closes the remote *sftp.File on abort.
func TestSFTPOpReadChunkedTimeoutClosesFile(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	keyPEM, _ := testKeyPEM(t)

	// 1. Happy multi-chunk read (200 KiB > 64 KiB chunk size).
	rootDir := t.TempDir()
	bigPayload := bytes.Repeat([]byte("0123456789ABCDEF"), 12*1024+512) // 200 KiB
	bigPath := filepath.Join(rootDir, "big.bin")
	if err := os.WriteFile(bigPath, bigPayload, 0o644); err != nil {
		t.Fatalf("write big.bin: %v", err)
	}
	srvFast := newFakeSFTPSSHServer(t, rootDir, parsePublicKeyFromPEM(t, keyPEM))
	_, _, readyFast := connectTestSFTPSession(t, srvFast, keyPEM, sshModeSFTP)
	sftpFast := decodeSftpID(t, readyFast)

	okRep := decodeReply(t, sshSftpOp(sftpFast, mustSftpJSON(t, sshSftpOpRequest{
		Op:   "read",
		Path: bigPath,
	})))
	decoded, err := base64.StdEncoding.DecodeString(okRep["data_b64"].(string))
	if err != nil || !bytes.Equal(decoded, bigPayload) {
		t.Fatalf("multi-chunk read mismatch: len=%d err=%v", len(decoded), err)
	}

	// 2. Slow multi-chunk file aborts on timeout and closes remote *sftp.File.
	slowData := bytes.Repeat([]byte("Z"), 2*1024*1024) // 2 MiB (32 chunks of 64 KiB)
	slowReader := &slowClosingReaderAt{
		data:       slowData,
		chunkDelay: 45 * time.Millisecond,
		closedCh:   make(chan struct{}),
	}
	srvSlow := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		statFn: func(p string) (os.FileInfo, error) {
			return staticFileInfo{name: "slow.bin", size: int64(len(slowData)), mode: 0o644}, nil
		},
		readFn: func(p string) (io.ReaderAt, error) {
			return slowReader, nil
		},
	}
	srvSlow.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}
	_, _, readySlow := connectTestSFTPSession(t, srvSlow, keyPEM, sshModeSFTP)
	sftpSlow := decodeSftpID(t, readySlow)

	start := time.Now()
	timeoutRep := decodeReply(t, sshSftpOp(sftpSlow, mustSftpJSON(t, sshSftpOpRequest{
		Op:        "read",
		Path:      "/slow.bin",
		TimeoutMs: 90,
	})))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("slow chunked read took %v, want prompt ~90ms timeout", elapsed)
	}
	if timeoutRep["code"] != sshErrTimeout {
		t.Fatalf("slow chunked read = %v, want code=%s", timeoutRep, sshErrTimeout)
	}

	select {
	case <-slowReader.closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for aborted chunked read to close remote *sftp.File")
	}

	// Confirm the reader stopped early rather than draining all 2 MiB (~64+ 32KiB SFTP packets).
	if gotReads := slowReader.reads.Load(); gotReads > 16 {
		t.Fatalf("aborted chunked read issued %d ReadAt calls, expected early stop", gotReads)
	}
}

// TestSFTPOpAbandonedCapClosesOnlySFTPHandle verifies that when repeated
// timed-out sshSftpOp calls reach sshSftpMaxAbandonedOps on one SFTP handle,
// ONLY that handle's *sftp.Client is closed — unblocking stuck RPCs and
// rejecting further ops on that handle fast with session_closed — while
// sibling SFTP handles and the parent terminal PTY remain completely healthy.
func TestSFTPOpAbandonedCapClosesOnlySFTPHandle(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	origCap := sshSftpMaxAbandonedOps
	sshSftpMaxAbandonedOps = 3
	t.Cleanup(func() { sshSftpMaxAbandonedOps = origCap })

	keyPEM, _ := testKeyPEM(t)
	releaseHung := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHung) }) }
	t.Cleanup(release)

	srv := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		statFn: func(p string) (os.FileInfo, error) {
			if p == "/hung" {
				<-releaseHung
				return staticFileInfo{name: "hung", size: 1, mode: 0o644}, nil
			}
			return staticFileInfo{name: sftpBaseName(p), size: 123, mode: 0o644}, nil
		},
	}
	srv.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}

	sessID, termEv, _ := connectTestSFTPSession(t, srv, keyPEM, sshModeTerminal)
	sftpHung := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessID)))
	sftpSibling := decodeSftpID(t, decodeReply(t, sshSftpOpen(sessID)))
	defer sshSftpClose(sftpHung)
	defer sshSftpClose(sftpSibling)

	sftpMu.Lock()
	hungHandle := sftpHandles[sftpHung]
	sftpMu.Unlock()
	if hungHandle == nil {
		t.Fatal("expected sftpHung handle in registry")
	}

	// Trigger 3 consecutive timeouts on sftpHung to hit the abandoned-op cap.
	for i := 0; i < 3; i++ {
		rep := decodeReply(t, sshSftpOp(sftpHung, mustSftpJSON(t, sshSftpOpRequest{
			Op:        "stat",
			Path:      "/hung",
			TimeoutMs: 40,
		})))
		if rep["code"] != sshErrTimeout {
			t.Fatalf("timeout #%d = %v, want code=%s", i+1, rep, sshErrTimeout)
		}
	}

	// Even while the remote /hung handler is still blocked, closing h.client
	// must unblock all 3 abandoned client pkg/sftp goroutines (abandonedOps -> 0).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hungHandle.isClosed() && hungHandle.abandonedOps.Load() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !hungHandle.isClosed() || hungHandle.abandonedOps.Load() != 0 {
		t.Fatalf("abandoned handle did not close and unblock stuck ops: closed=%v abandoned=%d",
			hungHandle.isClosed(), hungHandle.abandonedOps.Load())
	}

	// Subsequent ops on sftpHung fail immediately with session_closed.
	fastFail := decodeReply(t, sshSftpOp(sftpHung, mustSftpJSON(t, sshSftpOpRequest{
		Op:        "stat",
		Path:      "/ok",
		TimeoutMs: 5000,
	})))
	if fastFail["code"] != sshErrSessionClosed {
		t.Fatalf("op on abandoned sftpHung = %v, want code=%s", fastFail, sshErrSessionClosed)
	}

	// Sibling SFTP handle on the same terminal session must remain healthy.
	sibRep := decodeReply(t, sshSftpOp(sftpSibling, mustSftpJSON(t, sshSftpOpRequest{
		Op:        "stat",
		Path:      "/ok",
		TimeoutMs: 3000,
	})))
	entry, ok := sibRep["entry"].(map[string]any)
	if !ok || entry["size"] != float64(123) {
		t.Fatalf("sibling sftp handle stat(/ok) = %v, want size=123", sibRep)
	}

	// Parent terminal PTY must remain completely unaffected.
	if rc := sshWrite(sessID, []byte("parent-terminal-isolated\n")); rc != 0 {
		t.Fatalf("sshWrite on parent terminal = %d, want 0", rc)
	}
	termEv.waitFor(t, 2*time.Second, func(_ []sshTestEvent) bool {
		return bytes.Contains([]byte(termEv.allStdout()), []byte("parent-terminal-isolated\n"))
	})

	// Release the server's blocked /hung handler so RequestServer.Serve's
	// worker WaitGroup can finish, and confirm ONLY sftpHung closed on the server.
	release()
	select {
	case <-srv.sftpClosedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not observe sftpHung subsystem close")
	}
	if got := srv.closedSftp.Load(); got != 1 {
		t.Fatalf("server closedSftp = %d, want 1 (only sftpHung)", got)
	}
}

func TestSFTPJoinPathAndBaseName(t *testing.T) {
	joinCases := []struct {
		name   string
		parent string
		child  string
		want   string
	}{
		// Windows native drive paths normalized to canonical SFTP /X:/...
		{name: "win_backslash_dir", parent: `C:\Users\Alice\repo`, child: "README.md", want: "/C:/Users/Alice/repo/README.md"},
		{name: "win_backslash_trailing", parent: `C:\Users\Alice\repo\`, child: "README.md", want: "/C:/Users/Alice/repo/README.md"},
		{name: "win_forward_dir", parent: "C:/Users/Alice/repo", child: "README.md", want: "/C:/Users/Alice/repo/README.md"},
		{name: "win_lowercase_drive", parent: `c:\Users\Alice\repo`, child: "README.md", want: "/C:/Users/Alice/repo/README.md"},
		{name: "win_drive_root_backslash", parent: `C:\`, child: "Users", want: "/C:/Users"},
		{name: "win_drive_root_forward", parent: "C:/", child: "Users", want: "/C:/Users"},
		{name: "win_drive_root_bare", parent: "C:", child: "Users", want: "/C:/Users"},
		{name: "win_sftp_drive_root_bare", parent: "/C:", child: "Users", want: "/C:/Users"},
		{name: "win_sftp_drive_root_slash", parent: "/D:/", child: "file.txt", want: "/D:/file.txt"},
		{name: "win_sftp_drive_root_backslash", parent: `/D:\`, child: "file.txt", want: "/D:/file.txt"},
		{name: "win_sftp_drive_dir", parent: "/D:/work/repo/", child: "main.go", want: "/D:/work/repo/main.go"},
		{name: "win_sftp_lowercase_drive", parent: `/d:\work`, child: "main.go", want: "/D:/work/main.go"},

		// POSIX paths remain completely unchanged
		{name: "posix_root", parent: "/", child: "etc", want: "/etc"},
		{name: "posix_empty", parent: "", child: "etc", want: "/etc"},
		{name: "posix_home", parent: "/home/dev", child: "repo", want: "/home/dev/repo"},
		{name: "posix_home_trailing", parent: "/home/dev/", child: "repo", want: "/home/dev/repo"},
		{name: "posix_literal_backslash", parent: `/home/dev/dir\name`, child: "file.txt", want: `/home/dev/dir\name/file.txt`},
		// Non-drive paths are not mangled into drive paths
		{name: "drive_relative_not_mangled", parent: "C:rel", child: "a.txt", want: "C:rel/a.txt"},
		{name: "unc_not_mangled_into_drive", parent: `\\server\share`, child: "a.txt", want: `\\server\share/a.txt`},
	}
	for _, tc := range joinCases {
		t.Run("join/"+tc.name, func(t *testing.T) {
			if got := sftpJoinPath(tc.parent, tc.child); got != tc.want {
				t.Fatalf("sftpJoinPath(%q, %q) = %q, want %q", tc.parent, tc.child, got, tc.want)
			}
		})
	}

	baseCases := []struct {
		name string
		in   string
		want string
	}{
		{name: "win_backslash_dir", in: `C:\Users\Alice\repo`, want: "repo"},
		{name: "win_backslash_trailing", in: `C:\Users\Alice\repo\`, want: "repo"},
		{name: "win_forward_dir", in: "C:/Users/Alice/README.md", want: "README.md"},
		{name: "win_sftp_dir", in: "/C:/Users/Alice/repo", want: "repo"},
		{name: "win_drive_root_backslash", in: `C:\`, want: "C:"},
		{name: "win_drive_root_forward", in: "C:/", want: "C:"},
		{name: "win_drive_root_bare", in: "C:", want: "C:"},
		{name: "win_sftp_drive_root_bare", in: "/C:", want: "C:"},
		{name: "win_sftp_drive_root_slash", in: "/D:/", want: "D:"},
		{name: "win_lowercase_drive_root", in: `d:\`, want: "D:"},
		{name: "posix_root", in: "/", want: "/"},
		{name: "posix_multi_root", in: "///", want: "/"},
		{name: "posix_home", in: "/home/dev", want: "dev"},
		{name: "posix_home_trailing", in: "/home/dev/", want: "dev"},
		{name: "posix_literal_backslash", in: `/home/dev/foo\bar`, want: `foo\bar`},
		{name: "plain_name", in: "notes.txt", want: "notes.txt"},
		{name: "empty", in: "", want: ""},
	}
	for _, tc := range baseCases {
		t.Run("base/"+tc.name, func(t *testing.T) {
			if got := sftpBaseName(tc.in); got != tc.want {
				t.Fatalf("sftpBaseName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSFTPListNormalizesWindowsDrivePaths(t *testing.T) {
	t.Cleanup(resetLibtunnClient)

	keyPEM, _ := testKeyPEM(t)
	srv := newFakeSFTPSSHServer(t, t.TempDir(), parsePublicKeyFromPEM(t, keyPEM))
	handler := &customSFTPHandler{
		listFn: func(p string) ([]os.FileInfo, error) {
			switch p {
			case `/C:\Users\Alice\repo`, `C:\Users\Alice\repo`, "/C:/Users/Alice/repo":
				return []os.FileInfo{
					staticFileInfo{name: "README.md", size: 12, mode: 0o644},
				}, nil
			case `/C:\`, `C:\`, "/C:/", "/C:":
				return []os.FileInfo{
					staticFileInfo{name: "Users", size: 0, mode: os.ModeDir | 0o755},
				}, nil
			case "/D:", "/D:/":
				return []os.FileInfo{
					staticFileInfo{name: "file.txt", size: 4, mode: 0o644},
				}, nil
			default:
				return nil, sftp.ErrSSHFxNoSuchFile
			}
		},
	}
	srv.handlers = &sftp.Handlers{
		FileGet:  handler,
		FilePut:  handler,
		FileCmd:  handler,
		FileList: handler,
	}

	_, _, ready := connectTestSFTPSession(t, srv, keyPEM, sshModeSFTP)
	sftpID := decodeSftpID(t, ready)

	cases := []struct {
		reqPath  string
		wantName string
		wantPath string
	}{
		{reqPath: `C:\Users\Alice\repo`, wantName: "README.md", wantPath: "/C:/Users/Alice/repo/README.md"},
		{reqPath: `C:\`, wantName: "Users", wantPath: "/C:/Users"},
		{reqPath: "/D:/", wantName: "file.txt", wantPath: "/D:/file.txt"},
	}
	for _, tc := range cases {
		var rep sshSftpListReply
		raw := sshSftpOp(sftpID, mustSftpJSON(t, sshSftpOpRequest{Op: "list", Path: tc.reqPath}))
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			t.Fatalf("list(%q) unmarshal %q: %v", tc.reqPath, raw, err)
		}
		if len(rep.Entries) != 1 || rep.Entries[0].Name != tc.wantName || rep.Entries[0].Path != tc.wantPath {
			t.Fatalf("list(%q) = %+v, want [{Name:%q Path:%q}]", tc.reqPath, rep.Entries, tc.wantName, tc.wantPath)
		}
	}
}
