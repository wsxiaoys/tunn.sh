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
		"",
		"Ops",
		"UPPER",
		"has space",
		"-leading",
		"_leading",
		"bad.dot",
		"bad/slash",
		"bad@at",
		"bad:colon",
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
		"",
		"ftp://exec.example",
		"not-a-url",
		"https://",
		"https://user:pass@exec.example",
		"https://exec.example#frag",
		"https://exec.example/prefix",
		"https://exec.example?foo=bar",
		"https://exec.example/?foo=bar",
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
		{
			name: "unknown_cap",
			spec: ExecUpstreamSpec{URL: "https://ops.example", Ticket: true, Caps: []string{"bogus"}},
			want: "unknown cap",
		},
		{
			name: "removed_relays_cap",
			spec: ExecUpstreamSpec{URL: "https://ops.example", Ticket: true, Caps: []string{"relays"}},
			want: "unknown cap",
		},
		{
			name: "duplicate_cap",
			spec: ExecUpstreamSpec{URL: "https://ops.example", Ticket: true, Caps: []string{ExecCapTouch, ExecCapTouch}},
			want: "duplicate cap",
		},
		{
			name: "caps_without_ticket",
			spec: ExecUpstreamSpec{URL: "https://ops.example", Ticket: false, Caps: []string{ExecCapTouch}},
			want: "caps require ticket",
		},
		{
			name: "touch_and_amp_without_ticket",
			spec: ExecUpstreamSpec{URL: "https://ops.example", Ticket: false, Caps: []string{ExecCapTouch, ExecCapAmp}},
			want: "caps require ticket",
		},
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
	if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
		t.Fatal(err)
	}

	// Unconfigured username falls through to normal room/command behavior instead of returning "not configured".
	cl := dialSSHAs(t, addr, "ops", sshSigner)
	out, errOut, code := runSSH(t, cl, "help")
	if code != 0 || errOut != "" || !strings.Contains(out, "tunn.sh") {
		t.Errorf("ops@ help when unconfigured = (%d, %q, %q), want normal help output", code, out, errOut)
	}

	out, errOut, code = runSSH(t, cl, "status")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown command "status"`) {
		t.Errorf("ops@ status when unconfigured = (%d, %q, %q), want exit 2 unknown command", code, out, errOut)
	}
}

func TestExecSSHMultiUpstream(t *testing.T) {
	t.Parallel()

	type capturedReq struct {
		path string
		ts   string
		sig  string
		body []byte
	}
	var mu sync.Mutex
	var alphaReq, betaReq capturedReq
	var alphaHits, betaHits atomic.Int32

	alphaUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		alphaHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		alphaReq = capturedReq{
			path: r.URL.Path,
			ts:   r.Header.Get("X-Tunn-Timestamp"),
			sig:  r.Header.Get("X-Tunn-Signature"),
			body: body,
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "from alpha\n")
	}))
	t.Cleanup(alphaUpstream.Close)

	betaUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		betaHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		betaReq = capturedReq{
			path: r.URL.Path,
			ts:   r.Header.Get("X-Tunn-Timestamp"),
			sig:  r.Header.Get("X-Tunn-Signature"),
			body: body,
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "from beta\n")
	}))
	t.Cleanup(betaUpstream.Close)

	s := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"alpha": {URL: alphaUpstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
			"beta":  {URL: betaUpstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	hostPub := sshHostEd25519PublicKey(t, s)
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}

	// alpha@ routes to alphaUpstream with user="alpha".
	alphaCl := dialSSHAs(t, addr, "alpha", sshSigner)
	out, errOut, code := runSSH(t, alphaCl, "run --one")
	if code != 0 || out != "from alpha\n" || errOut != "" {
		t.Fatalf("alpha@ = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "from alpha\n")
	}
	if alphaHits.Load() != 1 || betaHits.Load() != 0 {
		t.Fatalf("hits after alpha@ = (alpha=%d, beta=%d), want (1, 0)", alphaHits.Load(), betaHits.Load())
	}
	mu.Lock()
	gotAlpha := alphaReq
	mu.Unlock()
	verifyExecEd25519Signature(t, hostPub, http.MethodPost, "/v1/exec", gotAlpha.ts, gotAlpha.body, gotAlpha.sig)
	var alphaPayload execRequest
	if err := json.Unmarshal(gotAlpha.body, &alphaPayload); err != nil {
		t.Fatal(err)
	}
	if alphaPayload.User != "alpha" || alphaPayload.RoomID != room.ID || !strings.HasPrefix(alphaPayload.Ticket, "tk_") {
		t.Errorf("alpha payload = %+v, want user=alpha room=%s ticket=tk_...", alphaPayload, room.ID)
	}

	// beta@ routes to betaUpstream with user="beta".
	betaCl := dialSSHAs(t, addr, "beta", sshSigner)
	out, errOut, code = runSSH(t, betaCl, "deploy")
	if code != 0 || out != "from beta\n" || errOut != "" {
		t.Fatalf("beta@ = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "from beta\n")
	}
	if alphaHits.Load() != 1 || betaHits.Load() != 1 {
		t.Fatalf("hits after beta@ = (alpha=%d, beta=%d), want (1, 1)", alphaHits.Load(), betaHits.Load())
	}
	mu.Lock()
	gotBeta := betaReq
	mu.Unlock()
	verifyExecEd25519Signature(t, hostPub, http.MethodPost, "/v1/exec", gotBeta.ts, gotBeta.body, gotBeta.sig)
	var betaPayload execRequest
	if err := json.Unmarshal(gotBeta.body, &betaPayload); err != nil {
		t.Fatal(err)
	}
	if betaPayload.User != "beta" || betaPayload.RoomID != room.ID || !strings.HasPrefix(betaPayload.Ticket, "tk_") {
		t.Errorf("beta payload = %+v, want user=beta room=%s ticket=tk_...", betaPayload, room.ID)
	}

	// Unconfigured username gamma@ falls through to normal SSH behavior without hitting either upstream.
	gammaCl := dialSSHAs(t, addr, "gamma", sshSigner)
	out, errOut, code = runSSH(t, gammaCl, "help")
	if code != 0 || errOut != "" || !strings.Contains(out, "tunn.sh") {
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

	var (
		mu      sync.Mutex
		gotPath string
		gotTS   string
		gotSig  string
		gotXFF  string
		gotBody []byte
	)
	streamStarted := make(chan struct{}, 1)
	streamCanceled := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotTS = r.Header.Get("X-Tunn-Timestamp")
		gotSig = r.Header.Get("X-Tunn-Signature")
		gotXFF = r.Header.Get("X-Forwarded-For")
		gotBody = body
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

	s := newSSHTestServer(t, Config{
		ExecUpstreams: map[string]ExecUpstreamSpec{
			testUser: {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	hostPub := sshHostEd25519PublicKey(t, s)
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	enrolledSigner, enrolledKey := mintSigner(t)
	if _, err := s.Mesh.EnrollDevice(room.ID, enrolledKey, "iphone"); err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	// Unknown key is refused before hitting upstream.
	{
		cl := dialSSHAs(t, addr, testUser, unknownSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, "create a room") {
			t.Errorf("unknown key exec = (%d, %q, %q), want exit 1 create a room", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("unknown key hit upstream (%d times)", hits.Load())
		}
	}

	// Node-only key is refused before hitting upstream.
	{
		cl := dialSSHAs(t, addr, testUser, nodeSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, "device key") {
			t.Errorf("node key exec = (%d, %q, %q), want exit 1 device key", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("node key hit upstream (%d times)", hits.Load())
		}
	}

	// Enrolled device is allowed to invoke exec upstream.
	{
		mode.Store("ok")
		cl := dialSSHAs(t, addr, testUser, enrolledSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 0 || out != "exec stdout\n" || errOut != "" {
			t.Errorf("enrolled device exec = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec stdout\n")
		}
	}

	cl := dialSSHAs(t, addr, testUser, sshSigner)

	// 200 OK with args: verify Ed25519 signature, headers, and JSON body.
	{
		mode.Store("ok")
		out, errOut, code := runSSH(t, cl, "launch --size large")
		if code != 0 || out != "exec stdout\n" || errOut != "" {
			t.Fatalf("exec 200 = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec stdout\n")
		}
		mu.Lock()
		path, ts, sig, xff, body := gotPath, gotTS, gotSig, gotXFF, append([]byte(nil), gotBody...)
		mu.Unlock()
		if path != "/v1/exec" {
			t.Errorf("path = %q, want /v1/exec", path)
		}
		tsInt, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			t.Fatalf("X-Tunn-Timestamp = %q: %v", ts, err)
		}
		if diff := time.Now().Unix() - tsInt; diff < -10 || diff > 10 {
			t.Errorf("X-Tunn-Timestamp %d too far from now", tsInt)
		}
		verifyExecEd25519Signature(t, hostPub, http.MethodPost, "/v1/exec", ts, body, sig)

		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("unmarshal body %q: %v", string(body), err)
		}
		if len(payload) != 4 {
			t.Errorf("payload keys = %v, want exactly user, room_id, ticket, args", payload)
		}
		if payload["user"] != testUser {
			t.Errorf("user = %v, want %q", payload["user"], testUser)
		}
		if payload["room_id"] != room.ID {
			t.Errorf("room_id = %v, want %q", payload["room_id"], room.ID)
		}
		if tk, _ := payload["ticket"].(string); !strings.HasPrefix(tk, "tk_") {
			t.Errorf("ticket = %q, want tk_ prefix", tk)
		}
		if xff != "127.0.0.1" {
			t.Errorf("X-Forwarded-For = %q, want 127.0.0.1", xff)
		}
		var typed struct {
			Args []string `json:"args"`
		}
		if err := json.Unmarshal(body, &typed); err != nil {
			t.Fatal(err)
		}
		wantArgs := []string{"launch", "--size", "large"}
		if strings.Join(typed.Args, "\x00") != strings.Join(wantArgs, "\x00") {
			t.Errorf("args = %#v, want %#v", typed.Args, wantArgs)
		}
	}

	// Empty args marshal as [] rather than null.
	{
		mode.Store("ok")
		_, _, code := runSSH(t, cl, "")
		if code != 0 {
			t.Fatalf("exec (empty args) code = %d, want 0", code)
		}
		mu.Lock()
		body := string(gotBody)
		mu.Unlock()
		if !strings.Contains(body, `"args":[]`) {
			t.Errorf("empty args body = %s, want \"args\":[]", body)
		}
	}

	// 200 OK with X-Exit-Code trailer overrides exit code.
	{
		mode.Store("ok-trailer")
		out, errOut, code := runSSH(t, cl, "check")
		if code != 3 || out != "partial stdout\n" || errOut != "" {
			t.Errorf("exec 200 trailer = (%d, %q, %q), want (3, %q, \"\")", code, out, errOut, "partial stdout\n")
		}
	}

	// 400 Bad Request -> stderr, exit 2.
	{
		mode.Store("bad-request")
		out, errOut, code := runSSH(t, cl, "--bogus")
		if code != 2 || out != "" || errOut != "bad args\n" {
			t.Errorf("exec 400 = (%d, %q, %q), want (2, \"\", %q)", code, out, errOut, "bad args\n")
		}
	}

	// 402 Payment Required -> stderr, exit 1.
	{
		mode.Store("payment-required")
		out, errOut, code := runSSH(t, cl, "launch")
		if code != 1 || out != "" || errOut != "payment required\n" {
			t.Errorf("exec 402 = (%d, %q, %q), want (1, \"\", %q)", code, out, errOut, "payment required\n")
		}
	}

	// 500 Internal Server Error -> stderr, exit 1.
	{
		mode.Store("internal-error")
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || errOut != "upstream exploded\n" {
			t.Errorf("exec 500 = (%d, %q, %q), want (1, \"\", %q)", code, out, errOut, "upstream exploded\n")
		}
	}

	// 200 OK truncated mid-stream -> exit 1 with generic error, no upstream URL leak.
	{
		mode.Store("mid-stream-eof")
		out, errOut, code := runSSH(t, cl, "logs")
		if code != 1 || out != "partial" || !strings.Contains(errOut, testUser+" stream interrupted") {
			t.Errorf("exec mid-stream EOF = (%d, %q, %q), want (1, %q, stderr containing %q)", code, out, errOut, "partial", testUser+" stream interrupted")
		}
		if strings.Contains(errOut, upstream.URL) {
			t.Errorf("mid-stream EOF stderr leaked upstream URL: %q", errOut)
		}
	}

	// Client closing SSH session cancels the upstream HTTP request.
	{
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
		buf := make([]byte, len("started\n"))
		if _, err := io.ReadFull(stdout, buf); err != nil {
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
	}

	// Trailing slash in ExecUpstreams still posts to /v1/exec with valid Ed25519 signature.
	{
		mode.Store("ok")
		sSlash := newSSHTestServer(t, Config{
			ExecUpstreams: map[string]ExecUpstreamSpec{
				testUser: {URL: upstream.URL + "/", Ticket: true, Caps: []string{ExecCapTouch}},
			},
		})
		slashPub := sshHostEd25519PublicKey(t, sSlash)
		addrSlash := listenSSHTest(t, sSlash, false).Addr().String()
		slashSigner, slashKey := mintSigner(t)
		if _, err := sSlash.Mesh.Store.CreateRoom(slashKey); err != nil {
			t.Fatal(err)
		}
		clSlash := dialSSHAs(t, addrSlash, testUser, slashSigner)
		out, errOut, code := runSSH(t, clSlash, "status")
		if code != 0 || out != "exec stdout\n" || errOut != "" {
			t.Fatalf("exec with trailing slash = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "exec stdout\n")
		}
		mu.Lock()
		path, ts, sig, body := gotPath, gotTS, gotSig, append([]byte(nil), gotBody...)
		mu.Unlock()
		if path != "/v1/exec" {
			t.Errorf("trailing slash path = %q, want /v1/exec", path)
		}
		verifyExecEd25519Signature(t, slashPub, http.MethodPost, "/v1/exec", ts, body, sig)
	}

	// Missing execSigner fails closed without contacting upstream.
	{
		sNoKey := newSSHTestServer(t, Config{
			ExecUpstreams: map[string]ExecUpstreamSpec{
				testUser: {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
			},
		})
		sNoKey.execSigner = nil
		addrNoKey := listenSSHTest(t, sNoKey, false).Addr().String()
		noKeySigner, noKeyPub := mintSigner(t)
		if _, err := sNoKey.Mesh.Store.CreateRoom(noKeyPub); err != nil {
			t.Fatal(err)
		}
		beforeHits := hits.Load()
		clNoKey := dialSSHAs(t, addrNoKey, testUser, noKeySigner)
		out, errOut, code := runSSH(t, clNoKey, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, testUser+" service unavailable") {
			t.Errorf("exec without signer = (%d, %q, %q), want (1, \"\", stderr containing %q)", code, out, errOut, testUser+" service unavailable")
		}
		if hits.Load() != beforeHits {
			t.Errorf("exec without signer contacted upstream (%d -> %d)", beforeHits, hits.Load())
		}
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
	if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
		t.Fatal(err)
	}
	cl := dialSSHAs(t, addr, "ops", sshSigner)

	out, errOut, code := runSSH(t, cl, "status")
	if code != 1 || out != "" || !strings.Contains(errOut, "ops service unavailable") {
		t.Fatalf("exec transport error = (%d, %q, %q), want exit 1 with ops service unavailable", code, out, errOut)
	}
	if strings.Contains(errOut, deadURL) {
		t.Errorf("stderr leaked upstream URL: %q", errOut)
	}
}

func TestExecSSHTicketPermission(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		gotReq     execRequest
		gotRawBody []byte
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed execRequest
		_ = json.Unmarshal(body, &parsed)
		mu.Lock()
		gotReq = parsed
		gotRawBody = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	}))
	t.Cleanup(upstream.Close)

	t.Run("ticket_false_skips_mint_and_sends_empty", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"cmd": {URL: upstream.URL, Ticket: false},
			},
		})
		// Clear ticketKey so any attempt to mint a ticket would fail deterministically.
		s.ticketKey = nil
		addr := listenSSHTest(t, s, false).Addr().String()

		sshSigner, sshKey := mintSigner(t)
		room, err := s.Mesh.Store.CreateRoom(sshKey)
		if err != nil {
			t.Fatal(err)
		}
		cl := dialSSHAs(t, addr, "cmd", sshSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 0 || out != "ok\n" || errOut != "" {
			t.Fatalf("cmd status with Ticket=false and nil ticketKey = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "ok\n")
		}
		mu.Lock()
		req := gotReq
		raw := string(gotRawBody)
		mu.Unlock()
		if req.Ticket != "" {
			t.Errorf("Ticket = %q, want empty (raw body: %s)", req.Ticket, raw)
		}
		if req.User != "cmd" || req.RoomID != room.ID {
			t.Errorf("req = %+v, want User=cmd RoomID=%s", req, room.ID)
		}
	})

	t.Run("ticket_true_mints_non_empty_ticket", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"ops": {URL: upstream.URL, Ticket: true},
			},
		})
		addr := listenSSHTest(t, s, false).Addr().String()

		sshSigner, sshKey := mintSigner(t)
		if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
			t.Fatal(err)
		}
		cl := dialSSHAs(t, addr, "ops", sshSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 0 || out != "ok\n" || errOut != "" {
			t.Fatalf("ops status with Ticket=true = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "ok\n")
		}
		mu.Lock()
		req := gotReq
		mu.Unlock()
		if !strings.HasPrefix(req.Ticket, "tk_") {
			t.Errorf("Ticket = %q, want tk_ prefix", req.Ticket)
		}
	})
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
	h2Client := &http.Client{Transport: trClone}
	resp, err := h2Client.Get(srv.URL)
	if err != nil {
		t.Fatalf("HTTP/2 GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if gotProtoMajor != 2 {
		t.Fatalf("negotiated HTTP/%d, want HTTP/2", gotProtoMajor)
	}
}
