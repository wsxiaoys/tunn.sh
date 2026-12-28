package server

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

func sshHostEd25519PublicKey(t *testing.T, s *Server) ed25519.PublicKey {
	t.Helper()
	if len(s.SSH.HostSigners) == 0 {
		t.Fatal("server has no SSH host signers")
	}
	cpk, ok := s.SSH.HostSigners[0].PublicKey().(gossh.CryptoPublicKey)
	if !ok {
		t.Fatalf("SSH host public key %T does not implement CryptoPublicKey", s.SSH.HostSigners[0].PublicKey())
	}
	pub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		t.Fatalf("SSH host public key is %T, want ed25519.PublicKey", cpk.CryptoPublicKey())
	}
	if !bytes.Equal(pub, s.ExecPublicKey()) {
		t.Fatalf("ExecPublicKey() = %x, want SSH host public key %x", s.ExecPublicKey(), pub)
	}
	return pub
}

func verifyExecEd25519Signature(t *testing.T, pubKey ed25519.PublicKey, method, path, ts string, body []byte, gotSig string) {
	t.Helper()
	hexSig, ok := strings.CutPrefix(gotSig, "ed25519=")
	if !ok {
		t.Fatalf("X-Tunn-Signature = %q, want ed25519= prefix", gotSig)
	}
	sigBytes, err := hex.DecodeString(hexSig)
	if err != nil {
		t.Fatalf("X-Tunn-Signature hex decode %q: %v", hexSig, err)
	}
	if len(sigBytes) != ed25519.SignatureSize {
		t.Fatalf("X-Tunn-Signature decoded len = %d, want %d", len(sigBytes), ed25519.SignatureSize)
	}
	bodySum := sha256.Sum256(body)
	canonical := "tunn.sh/exec/v1\n" + method + "\n" + path + "\n" + ts + "\n" + hex.EncodeToString(bodySum[:])
	if !ed25519.Verify(pubKey, []byte(canonical), sigBytes) {
		t.Fatalf("ed25519.Verify failed for X-Tunn-Signature %q", gotSig)
	}
}

type capturedExecReq struct {
	path string
	ts   string
	sig  string
	xff  string
	body []byte
}

func newCaptureExecUpstream(t *testing.T, reply string) (*httptest.Server, *atomic.Int32, func() capturedExecReq) {
	t.Helper()
	var mu sync.Mutex
	var last capturedExecReq
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		last = capturedExecReq{
			path: r.URL.Path,
			ts:   r.Header.Get("X-Tunn-Timestamp"),
			sig:  r.Header.Get("X-Tunn-Signature"),
			xff:  r.Header.Get("X-Forwarded-For"),
			body: body,
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, func() capturedExecReq {
		mu.Lock()
		defer mu.Unlock()
		cp := last
		cp.body = append([]byte(nil), last.body...)
		return cp
	}
}

func TestExecConfigValidation(t *testing.T) {
	t.Parallel()
	newCfg := func(upstreams map[string]ExecUpstreamSpec) Config {
		return Config{
			HostKeyPath:   filepath.Join(t.TempDir(), "host_ed25519"),
			Public:        "tunn.sh",
			ExecUpstreams: upstreams,
		}
	}
	shorthand := func(u string) ExecUpstreamSpec {
		return ExecUpstreamSpec{URL: u, Ticket: true, Caps: []string{ExecCapTouch}}
	}

	t.Run("non_ed25519_host_key", func(t *testing.T) {
		t.Parallel()
		ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := gossh.MarshalPrivateKey(ecKey, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = New(Config{
			HostKeyPEM:    pem.EncodeToMemory(block),
			Public:        "tunn.sh",
			ExecUpstreams: map[string]ExecUpstreamSpec{"ops": shorthand("https://ops.example")},
		})
		if err == nil || !strings.Contains(err.Error(), "Ed25519") {
			t.Fatalf("New(exec with ECDSA host key) err = %v, want Ed25519 error", err)
		}
	})

	t.Run("reserved_skills_user", func(t *testing.T) {
		t.Parallel()
		_, err := New(newCfg(map[string]ExecUpstreamSpec{skillsUser: shorthand("https://skills.example")}))
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("New(skills user) err = %v, want reserved username error", err)
		}
	})

	for _, badUser := range []string{
		"", "Ops", "UPPER", "has space", "-leading", "_leading",
		"bad.dot", "bad/slash", "bad@at", "bad:colon",
	} {
		t.Run("bad_user_"+badUser, func(t *testing.T) {
			t.Parallel()
			_, err := New(newCfg(map[string]ExecUpstreamSpec{badUser: shorthand("https://exec.example")}))
			if err == nil || !strings.Contains(err.Error(), "bad exec upstream user") {
				t.Fatalf("New(user=%q) err = %v, want bad exec upstream user error", badUser, err)
			}
		})
	}

	for _, bad := range []string{
		"", "ftp://exec.example", "not-a-url", "https://",
		"https://user:pass@exec.example", "https://exec.example#frag",
		"https://exec.example/prefix", "https://exec.example?foo=bar", "https://exec.example/?foo=bar",
	} {
		t.Run("bad_url_"+bad, func(t *testing.T) {
			t.Parallel()
			_, err := New(newCfg(map[string]ExecUpstreamSpec{"ops": shorthand(bad)}))
			if err == nil || !strings.Contains(err.Error(), "bad exec upstream") {
				t.Fatalf("New(%q) err = %v, want bad exec upstream error", bad, err)
			}
		})
	}

	for _, tc := range []struct {
		name string
		spec ExecUpstreamSpec
		want string
	}{
		{"unknown_cap", ExecUpstreamSpec{URL: "https://ops.example", Ticket: true, Caps: []string{"bogus"}}, "unknown cap"},
		{"removed_relays_cap", ExecUpstreamSpec{URL: "https://ops.example", Ticket: true, Caps: []string{"relays"}}, "unknown cap"},
		{"duplicate_cap", ExecUpstreamSpec{URL: "https://ops.example", Ticket: true, Caps: []string{ExecCapTouch, ExecCapTouch}}, "duplicate cap"},
		{"caps_without_ticket", ExecUpstreamSpec{URL: "https://ops.example", Ticket: false, Caps: []string{ExecCapTouch}}, "caps require ticket"},
		{"touch_and_amp_without_ticket", ExecUpstreamSpec{URL: "https://ops.example", Ticket: false, Caps: []string{ExecCapTouch, ExecCapAmp}}, "caps require ticket"},
	} {
		t.Run("bad_spec_"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New(newCfg(map[string]ExecUpstreamSpec{"ops": tc.spec}))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New(%+v) err = %v, want error containing %q", tc.spec, err, tc.want)
			}
		})
	}

	t.Run("valid_multi_config", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg(map[string]ExecUpstreamSpec{
			"alpha":   shorthand("https://alpha.example"),
			"beta_2":  {URL: "http://127.0.0.1:8090", Ticket: false},
			"0-gamma": {URL: "https://gamma.example:8443", Ticket: true, Caps: []string{ExecCapTouch}},
			"amp":     {URL: "https://amp.example", Ticket: false, Caps: []string{ExecCapAmp}},
		}))
		if err != nil {
			t.Fatalf("New(valid exec config) unexpected err: %v", err)
		}
		defer s.Close()
		sshHostEd25519PublicKey(t, s)
	})

	t.Run("ephemeral_host_key_valid", func(t *testing.T) {
		t.Parallel()
		s, err := New(Config{
			Public:        "tunn.sh",
			ExecUpstreams: map[string]ExecUpstreamSpec{"ops": shorthand("https://ops.example")},
		})
		if err != nil {
			t.Fatalf("New(ephemeral host key exec config) unexpected err: %v", err)
		}
		defer s.Close()
		sshHostEd25519PublicKey(t, s)
	})

	t.Run("trailing_slash_normalized", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg(map[string]ExecUpstreamSpec{"ops": shorthand("https://ops.example/")}))
		if err != nil {
			t.Fatalf("New(trailing slash exec config) unexpected err: %v", err)
		}
		defer s.Close()
		if s.execUpstreams["ops"].URL.Path != "" {
			t.Errorf("execUpstreams[ops].URL.Path = %q, want empty", s.execUpstreams["ops"].URL.Path)
		}
	})
}

func TestExecSSHUnconfiguredFallsThrough(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)
	sshSigner, sshKey := mintSigner(t)
	mustCreateRoom(t, s, sshKey)

	// Unconfigured username falls through to normal room/command behavior instead of returning "not configured".
	cl := dialSSHAs(t, addr, "ops", sshSigner)
	if out, errOut, code := runSSH(t, cl, "help"); code != 0 || errOut != "" || !strings.Contains(out, "tunn.sh") {
		t.Errorf("ops@ help when unconfigured = (%d, %q, %q), want normal help output", code, out, errOut)
	}
	if out, errOut, code := runSSH(t, cl, "status"); code != 2 || out != "" || !strings.Contains(errOut, `unknown command "status"`) {
		t.Errorf("ops@ status when unconfigured = (%d, %q, %q), want exit 2 unknown command", code, out, errOut)
	}
}

func TestExecSSHMultiUpstream(t *testing.T) {
	t.Parallel()

	alphaSrv, alphaHits, alphaLast := newCaptureExecUpstream(t, "from alpha\n")
	betaSrv, betaHits, betaLast := newCaptureExecUpstream(t, "from beta\n")

	s := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"alpha": {URL: alphaSrv.URL, Ticket: true, Caps: []string{ExecCapTouch}},
			"beta":  {URL: betaSrv.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	hostPub := sshHostEd25519PublicKey(t, s)
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	room := mustCreateRoom(t, s, sshKey)

	for _, tc := range []struct {
		user       string
		cmd        string
		wantOut    string
		wantAlpha  int32
		wantBeta   int32
		getCapture func() capturedExecReq
	}{
		{"alpha", "run --one", "from alpha\n", 1, 0, alphaLast},
		{"beta", "deploy", "from beta\n", 1, 1, betaLast},
	} {
		cl := dialSSHAs(t, addr, tc.user, sshSigner)
		if out, errOut, code := runSSH(t, cl, tc.cmd); code != 0 || out != tc.wantOut || errOut != "" {
			t.Fatalf("%s@ = (%d, %q, %q), want (0, %q, \"\")", tc.user, code, out, errOut, tc.wantOut)
		}
		if alphaHits.Load() != tc.wantAlpha || betaHits.Load() != tc.wantBeta {
			t.Fatalf("hits after %s@ = (alpha=%d, beta=%d), want (%d, %d)", tc.user, alphaHits.Load(), betaHits.Load(), tc.wantAlpha, tc.wantBeta)
		}
		got := tc.getCapture()
		verifyExecEd25519Signature(t, hostPub, http.MethodPost, "/v1/exec", got.ts, got.body, got.sig)
		var payload execRequest
		if err := json.Unmarshal(got.body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.User != tc.user || payload.RoomID != room.ID || !strings.HasPrefix(payload.Ticket, "tk_") {
			t.Errorf("%s payload = %+v, want user=%s room=%s ticket=tk_...", tc.user, payload, tc.user, room.ID)
		}
	}

	// Unconfigured username gamma@ falls through to normal SSH behavior without hitting either upstream.
	gammaCl := dialSSHAs(t, addr, "gamma", sshSigner)
	if out, errOut, code := runSSH(t, gammaCl, "help"); code != 0 || errOut != "" || !strings.Contains(out, "tunn.sh") {
		t.Errorf("gamma@ help = (%d, %q, %q), want normal help output", code, out, errOut)
	}
	if alphaHits.Load() != 1 || betaHits.Load() != 1 {
		t.Errorf("gamma@ hit an upstream: alpha=%d beta=%d", alphaHits.Load(), betaHits.Load())
	}
}

func TestExecSSHConfigured(t *testing.T) {
	t.Parallel()

	const testUser = "ops"

	var hits atomic.Int32
	var mode atomic.Value
	mode.Store("ok")

	var mu sync.Mutex
	var got capturedExecReq
	streamStarted := make(chan struct{}, 1)
	streamCanceled := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = capturedExecReq{
			path: r.URL.Path,
			ts:   r.Header.Get("X-Tunn-Timestamp"),
			sig:  r.Header.Get("X-Tunn-Signature"),
			xff:  r.Header.Get("X-Forwarded-For"),
			body: body,
		}
		mu.Unlock()

		switch mode.Load().(string) {
		case "ok":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "exec stdout\n")
		case "ok-trailer":
			w.Header().Set("Trailer", "X-Exit-Code")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "partial stdout\n")
			w.Header().Set("X-Exit-Code", "3")
		case "bad-request":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "bad args\n")
		case "payment-required":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "payment required\n")
		case "internal-error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream exploded\n")
		case "mid-stream-eof":
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, bufrw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = bufrw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
			_ = bufrw.Flush()
			_ = conn.Close()
		case "block-until-cancel":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "started\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case streamStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case streamCanceled <- struct{}{}:
			default:
			}
		}
	}))
	t.Cleanup(upstream.Close)
	lastCapture := func() capturedExecReq {
		mu.Lock()
		defer mu.Unlock()
		cp := got
		cp.body = append([]byte(nil), got.body...)
		return cp
	}

	s := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			testUser: {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	hostPub := sshHostEd25519PublicKey(t, s)
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	room := mustCreateRoom(t, s, sshKey)
	enrolledSigner, enrolledKey := mintSigner(t)
	mustEnrollDevice(t, s, room.ID, enrolledKey, "iphone")
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "gpu")
	unknownSigner, _ := mintSigner(t)

	// Unknown and node-only keys are refused before hitting upstream.
	for _, tc := range []struct {
		name    string
		signer  gossh.Signer
		wantErr string
	}{
		{"unknown key", unknownSigner, "create a room"},
		{"node key", nodeSigner, "device key"},
	} {
		cl := dialSSHAs(t, addr, testUser, tc.signer)
		if out, errOut, code := runSSH(t, cl, "status"); code != 1 || out != "" || !strings.Contains(errOut, tc.wantErr) {
			t.Errorf("%s exec = (%d, %q, %q), want exit 1 containing %q", tc.name, code, out, errOut, tc.wantErr)
		}
		if hits.Load() != 0 {
			t.Errorf("%s hit upstream (%d times)", tc.name, hits.Load())
		}
	}

	// Enrolled device is allowed to invoke exec upstream.
	mode.Store("ok")
	if out, errOut, code := runSSH(t, dialSSHAs(t, addr, testUser, enrolledSigner), "status"); code != 0 || out != "exec stdout\n" || errOut != "" {
		t.Errorf("enrolled device exec = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec stdout\n")
	}

	cl := dialSSHAs(t, addr, testUser, sshSigner)

	// 200 OK with args: verify Ed25519 signature, headers, and JSON body.
	mode.Store("ok")
	if out, errOut, code := runSSH(t, cl, "launch --size large"); code != 0 || out != "exec stdout\n" || errOut != "" {
		t.Fatalf("exec 200 = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec stdout\n")
	}
	req := lastCapture()
	if req.path != "/v1/exec" {
		t.Errorf("path = %q, want /v1/exec", req.path)
	}
	tsInt, err := strconv.ParseInt(req.ts, 10, 64)
	if err != nil {
		t.Fatalf("X-Tunn-Timestamp = %q: %v", req.ts, err)
	}
	if diff := time.Now().Unix() - tsInt; diff < -10 || diff > 10 {
		t.Errorf("X-Tunn-Timestamp %d too far from now", tsInt)
	}
	verifyExecEd25519Signature(t, hostPub, http.MethodPost, "/v1/exec", req.ts, req.body, req.sig)

	var payload map[string]any
	if err := json.Unmarshal(req.body, &payload); err != nil {
		t.Fatalf("unmarshal body %q: %v", string(req.body), err)
	}
	if len(payload) != 4 || payload["user"] != testUser || payload["room_id"] != room.ID {
		t.Errorf("payload = %v, want exact keys user=%q room_id=%q ticket args", payload, testUser, room.ID)
	}
	if tk, _ := payload["ticket"].(string); !strings.HasPrefix(tk, "tk_") {
		t.Errorf("ticket = %q, want tk_ prefix", tk)
	}
	if req.xff != "127.0.0.1" {
		t.Errorf("X-Forwarded-For = %q, want 127.0.0.1", req.xff)
	}
	var typed struct {
		Args []string `json:"args"`
	}
	if err := json.Unmarshal(req.body, &typed); err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"launch", "--size", "large"}
	if strings.Join(typed.Args, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Errorf("args = %#v, want %#v", typed.Args, wantArgs)
	}

	// Empty args marshal as [] rather than null.
	mode.Store("ok")
	if _, _, code := runSSH(t, cl, ""); code != 0 {
		t.Fatalf("exec (empty args) code = %d, want 0", code)
	}
	if body := string(lastCapture().body); !strings.Contains(body, `"args":[]`) {
		t.Errorf("empty args body = %s, want \"args\":[]", body)
	}

	// Upstream HTTP status codes and X-Exit-Code trailer mapping.
	for _, tc := range []struct {
		mode     string
		cmd      string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{"ok-trailer", "check", 3, "partial stdout\n", ""},
		{"bad-request", "--bogus", 2, "", "bad args\n"},
		{"payment-required", "launch", 1, "", "payment required\n"},
		{"internal-error", "status", 1, "", "upstream exploded\n"},
	} {
		mode.Store(tc.mode)
		if out, errOut, code := runSSH(t, cl, tc.cmd); code != tc.wantCode || out != tc.wantOut || errOut != tc.wantErr {
			t.Errorf("exec %s = (%d, %q, %q), want (%d, %q, %q)", tc.mode, code, out, errOut, tc.wantCode, tc.wantOut, tc.wantErr)
		}
	}

	// 200 OK truncated mid-stream -> exit 1 with generic error, no upstream URL leak.
	mode.Store("mid-stream-eof")
	if out, errOut, code := runSSH(t, cl, "logs"); code != 1 || out != "partial" || !strings.Contains(errOut, testUser+" stream interrupted") {
		t.Errorf("exec mid-stream EOF = (%d, %q, %q), want (1, %q, stderr containing %q)", code, out, errOut, "partial", testUser+" stream interrupted")
	} else if strings.Contains(errOut, upstream.URL) {
		t.Errorf("mid-stream EOF stderr leaked upstream URL: %q", errOut)
	}

	// Client closing SSH session cancels the upstream HTTP request.
	mode.Store("block-until-cancel")
	cancelCl := dialSSHAs(t, addr, testUser, sshSigner)
	sess, err := cancelCl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("follow"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(stdout, make([]byte, len("started\n"))); err != nil {
		t.Fatalf("read initial stream chunk: %v", err)
	}
	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upstream stream to start")
	}
	_ = sess.Close()
	_ = cancelCl.Close()
	select {
	case <-streamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upstream request cancellation")
	}

	// Trailing slash in ExecUpstreams still posts to /v1/exec with valid Ed25519 signature.
	mode.Store("ok")
	sSlash := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			testUser: {URL: upstream.URL + "/", Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	slashPub := sshHostEd25519PublicKey(t, sSlash)
	addrSlash := listenSSHTest(t, sSlash, false).Addr().String()
	slashSigner, slashKey := mintSigner(t)
	mustCreateRoom(t, sSlash, slashKey)
	if out, errOut, code := runSSH(t, dialSSHAs(t, addrSlash, testUser, slashSigner), "status"); code != 0 || out != "exec stdout\n" || errOut != "" {
		t.Fatalf("exec with trailing slash = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec stdout\n")
	}
	slashReq := lastCapture()
	if slashReq.path != "/v1/exec" {
		t.Errorf("trailing slash path = %q, want /v1/exec", slashReq.path)
	}
	verifyExecEd25519Signature(t, slashPub, http.MethodPost, "/v1/exec", slashReq.ts, slashReq.body, slashReq.sig)

	// Missing execSigner fails closed without contacting upstream.
	sNoKey := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			testUser: {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	sNoKey.execSigner = nil
	addrNoKey := listenSSHTest(t, sNoKey, false).Addr().String()
	noKeySigner, noKeyPub := mintSigner(t)
	mustCreateRoom(t, sNoKey, noKeyPub)
	beforeHits := hits.Load()
	if out, errOut, code := runSSH(t, dialSSHAs(t, addrNoKey, testUser, noKeySigner), "status"); code != 1 || out != "" || !strings.Contains(errOut, testUser+" service unavailable") {
		t.Errorf("exec without signer = (%d, %q, %q), want (1, \"\", stderr containing %q)", code, out, errOut, testUser+" service unavailable")
	}
	if hits.Load() != beforeHits {
		t.Errorf("exec without signer contacted upstream (%d -> %d)", beforeHits, hits.Load())
	}
}

func TestExecSSHTransportError(t *testing.T) {
	t.Parallel()
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	s := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"ops": {URL: deadURL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	mustCreateRoom(t, s, sshKey)
	out, errOut, code := runSSH(t, dialSSHAs(t, addr, "ops", sshSigner), "status")
	if code != 1 || out != "" || !strings.Contains(errOut, "ops service unavailable") {
		t.Fatalf("exec transport error = (%d, %q, %q), want exit 1 with ops service unavailable", code, out, errOut)
	}
	if strings.Contains(errOut, deadURL) {
		t.Errorf("stderr leaked upstream URL: %q", errOut)
	}
}

func TestExecSSHTicketPermission(t *testing.T) {
	t.Parallel()

	upstream, _, lastCapture := newCaptureExecUpstream(t, "ok\n")

	for _, tc := range []struct {
		name           string
		user           string
		ticket         bool
		clearTicketKey bool
	}{
		{"ticket_false_skips_mint_and_sends_empty", "cmd", false, true},
		{"ticket_true_mints_non_empty_ticket", "ops", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSSHTestServer(t, Config{
				ExecUpstreams: map[string]ExecUpstreamSpec{
					tc.user: {URL: upstream.URL, Ticket: tc.ticket},
				},
			})
			if tc.clearTicketKey {
				s.ticketKey = nil
			}
			addr := listenSSHTest(t, s, false).Addr().String()
			sshSigner, sshKey := mintSigner(t)
			room := mustCreateRoom(t, s, sshKey)
			if out, errOut, code := runSSH(t, dialSSHAs(t, addr, tc.user, sshSigner), "status"); code != 0 || out != "ok\n" || errOut != "" {
				t.Fatalf("%s status = (%d, %q, %q), want (0, %q, \"\")", tc.user, code, out, errOut, "ok\n")
			}
			raw := lastCapture().body
			var req execRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatal(err)
			}
			if tc.ticket {
				if !strings.HasPrefix(req.Ticket, "tk_") {
					t.Errorf("Ticket = %q, want tk_ prefix", req.Ticket)
				}
			} else if req.Ticket != "" {
				t.Errorf("Ticket = %q, want empty (raw body: %s)", req.Ticket, string(raw))
			}
			if req.User != tc.user || req.RoomID != room.ID {
				t.Errorf("req = %+v, want User=%s RoomID=%s", req, tc.user, room.ID)
			}
		})
	}
}

func TestExecHTTPClientEnablesHTTP2(t *testing.T) {
	t.Parallel()
	cl := newExecHTTPClient()
	tr, ok := cl.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T, want *http.Transport", cl.Transport)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("newExecHTTPClient().Transport.ForceAttemptHTTP2 = false, want true")
	}

	var gotProtoMajor int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProtoMajor = r.ProtoMajor
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	trClone := tr.Clone()
	trClone.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	resp, err := (&http.Client{Transport: trClone}).Get(srv.URL)
	if err != nil {
		t.Fatalf("HTTP/2 GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if gotProtoMajor != 2 {
		t.Fatalf("negotiated HTTP/%d, want HTTP/2", gotProtoMajor)
	}
}
