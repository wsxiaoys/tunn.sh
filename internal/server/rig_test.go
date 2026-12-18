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
	"sync/atomic"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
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
	if !bytes.Equal(pub, s.RigPublicKey()) {
		t.Fatalf("RigPublicKey() = %x, want SSH host public key %x", s.RigPublicKey(), pub)
	}
	return pub
}

func verifyRigEd25519Signature(t *testing.T, pubKey ed25519.PublicKey, method, path, ts string, body []byte, gotSig string) {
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
	canonical := "tunn.sh/rig-exec/v1\n" + method + "\n" + path + "\n" + ts + "\n" + hex.EncodeToString(bodySum[:])
	if !ed25519.Verify(pubKey, []byte(canonical), sigBytes) {
		t.Fatalf("ed25519.Verify failed for X-Tunn-Signature %q", gotSig)
	}
}

func TestRigConfigValidation(t *testing.T) {
	t.Parallel()
	newCfg := func(upstream string) Config {
		return Config{
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			Public:      "tunn.sh",
			RigUpstream: upstream,
		}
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
			HostKeyPEM:  pem.EncodeToMemory(block),
			Public:      "tunn.sh",
			RigUpstream: "https://rig.example",
		})
		if err == nil || !strings.Contains(err.Error(), "Ed25519") {
			t.Fatalf("New(rig with ECDSA host key) err = %v, want Ed25519 error", err)
		}
	})

	for _, bad := range []string{
		"ftp://rig.example",
		"not-a-url",
		"https://",
		"https://user:pass@rig.example",
		"https://rig.example#frag",
		"https://rig.example/prefix",
		"https://rig.example?foo=bar",
		"https://rig.example/?foo=bar",
	} {
		t.Run("bad_url_"+bad, func(t *testing.T) {
			t.Parallel()
			_, err := New(newCfg(bad))
			if err == nil || !strings.Contains(err.Error(), "bad rig upstream") {
				t.Fatalf("New(%q) err = %v, want bad rig upstream error", bad, err)
			}
		})
	}

	t.Run("valid_config", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg("https://rig.example"))
		if err != nil {
			t.Fatalf("New(valid rig config) unexpected err: %v", err)
		}
		defer s.Close()
		sshHostEd25519PublicKey(t, s)
	})

	t.Run("ephemeral_host_key_valid", func(t *testing.T) {
		t.Parallel()
		s, err := New(Config{
			Public:      "tunn.sh",
			RigUpstream: "https://rig.example",
		})
		if err != nil {
			t.Fatalf("New(ephemeral host key rig config) unexpected err: %v", err)
		}
		defer s.Close()
		sshHostEd25519PublicKey(t, s)
	})

	t.Run("trailing_slash_normalized", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg("https://rig.example/"))
		if err != nil {
			t.Fatalf("New(trailing slash rig config) unexpected err: %v", err)
		}
		defer s.Close()
		if s.rigUpstream.Path != "" {
			t.Errorf("rigUpstream.Path = %q, want empty", s.rigUpstream.Path)
		}
	})
}

func TestRigHTTPProxyThroughServer(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok:"+r.Method+":"+r.URL.Path)
	}))
	t.Cleanup(upstream.Close)

	t.Run("unconfigured_returns_404", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{WebAddr: "127.0.0.1:0"})
		for _, path := range []string{"/rig", "/rig/pay/abc"} {
			req := httptest.NewRequest(http.MethodGet, "https://tunn.sh"+path, nil)
			req.Host = "tunn.sh"
			rec := httptest.NewRecorder()
			s.Web.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s without RigUpstream = %d, want 404", path, rec.Code)
			}
		}
	})

	t.Run("configured_proxies", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{
			WebAddr:     "127.0.0.1:0",
			RigUpstream: upstream.URL,
		})
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/rig"},
			{http.MethodGet, "/rig/pay/abc"},
			{http.MethodPost, "/rig/pay/abc"},
		} {
			req := httptest.NewRequest(tc.method, "https://tunn.sh"+tc.path, nil)
			req.Host = "tunn.sh"
			rec := httptest.NewRecorder()
			s.Web.Handler.ServeHTTP(rec, req)
			want := "ok:" + tc.method + ":" + tc.path
			if rec.Code != http.StatusOK || rec.Body.String() != want {
				t.Errorf("%s %s = (%d, %q), want (200, %q)", tc.method, tc.path, rec.Code, rec.Body.String(), want)
			}
		}
	})
}

func TestRigSSHUnconfigured(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)
	sshSigner, sshKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
		t.Fatal(err)
	}

	rigCl := dialSSHAs(t, addr, rigUser, sshSigner)
	out, errOut, code := runSSH(t, rigCl, "status")
	if code != 1 || out != "" || !strings.Contains(errOut, "tunn.sh: rig is not configured on this server") {
		t.Errorf("rig@ when unconfigured = (%d, %q, %q), want exit 1 not configured", code, out, errOut)
	}

	cl := dialSSH(t, addr, sshSigner)
	out, errOut, code = runSSH(t, cl, "rig status")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown command "rig"`) {
		t.Errorf("tunn user rig subcommand = (%d, %q, %q), want exit 2 unknown command", code, out, errOut)
	}

	helpOut, helpErr, helpCode := runSSH(t, cl, "help")
	if helpCode != 0 || helpErr != "" {
		t.Fatalf("help = (%d, %q, %q), want exit 0", helpCode, helpOut, helpErr)
	}
	if strings.Contains(strings.ToLower(helpOut), "rig") {
		t.Errorf("help when unconfigured should omit rig, got:\n%s", helpOut)
	}
}

func TestRigSSHConfigured(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	var mode atomic.Value
	mode.Store("ok")

	var (
		gotPath string
		gotTS   string
		gotSig  string
		gotXFF  string
		gotBody []byte
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		gotPath = r.URL.Path
		gotTS = r.Header.Get("X-Tunn-Timestamp")
		gotSig = r.Header.Get("X-Tunn-Signature")
		gotXFF = r.Header.Get("X-Forwarded-For")
		gotBody = body

		switch mode.Load().(string) {
		case "ok":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "rig stdout\n")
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
		}
	}))
	t.Cleanup(upstream.Close)

	s := newSSHTestServer(t, Config{
		RigUpstream: upstream.URL,
	})
	hostPub := sshHostEd25519PublicKey(t, s)
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	appSigner, appKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, appKey, "iphone", store.KindApp); err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	// Help omits rig even when configured, and `rig` is not a tunn user subcommand.
	{
		cl := dialSSH(t, addr, sshSigner)
		out, errOut, code := runSSH(t, cl, "help")
		if code != 0 || errOut != "" {
			t.Fatalf("help = (%d, %q, %q), want exit 0", code, out, errOut)
		}
		if strings.Contains(strings.ToLower(out), "rig") {
			t.Errorf("help when configured should omit rig, got:\n%s", out)
		}

		out, errOut, code = runSSH(t, cl, "rig status")
		if code != 2 || out != "" || !strings.Contains(errOut, `unknown command "rig"`) {
			t.Errorf("tunn user rig subcommand when configured = (%d, %q, %q), want exit 2 unknown command", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("tunn user rig subcommand hit upstream (%d times)", hits.Load())
		}
	}

	// Paired app is refused before hitting upstream.
	{
		cl := dialSSHAs(t, addr, rigUser, appSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, "ssh device key") {
			t.Errorf("paired app rig = (%d, %q, %q), want exit 1 ssh device key", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("paired app hit upstream (%d times)", hits.Load())
		}
	}

	// Unknown key is refused before hitting upstream.
	{
		cl := dialSSHAs(t, addr, rigUser, unknownSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, "create a room") {
			t.Errorf("unknown key rig = (%d, %q, %q), want exit 1 create a room", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("unknown key hit upstream (%d times)", hits.Load())
		}
	}

	// Node-only key is refused before hitting upstream.
	{
		cl := dialSSHAs(t, addr, rigUser, nodeSigner)
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, "ssh device key") {
			t.Errorf("node key rig = (%d, %q, %q), want exit 1 ssh device key", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("node key hit upstream (%d times)", hits.Load())
		}
	}

	cl := dialSSHAs(t, addr, rigUser, sshSigner)

	// 200 OK with args: verify Ed25519 signature, headers, and JSON body.
	{
		mode.Store("ok")
		out, errOut, code := runSSH(t, cl, "launch --size large")
		if code != 0 || out != "rig stdout\n" || errOut != "" {
			t.Fatalf("rig 200 = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "rig stdout\n")
		}
		if gotPath != "/v1/exec" {
			t.Errorf("path = %q, want /v1/exec", gotPath)
		}
		tsInt, err := strconv.ParseInt(gotTS, 10, 64)
		if err != nil {
			t.Fatalf("X-Tunn-Timestamp = %q: %v", gotTS, err)
		}
		if diff := time.Now().Unix() - tsInt; diff < -10 || diff > 10 {
			t.Errorf("X-Tunn-Timestamp %d too far from now", tsInt)
		}
		verifyRigEd25519Signature(t, hostPub, http.MethodPost, "/v1/exec", gotTS, gotBody, gotSig)

		var payload map[string]any
		if err := json.Unmarshal(gotBody, &payload); err != nil {
			t.Fatalf("unmarshal body %q: %v", string(gotBody), err)
		}
		if len(payload) != 3 {
			t.Errorf("payload keys = %v, want exactly room_id, ticket, args", payload)
		}
		if payload["room_id"] != room.ID {
			t.Errorf("room_id = %v, want %q", payload["room_id"], room.ID)
		}
		if tk, _ := payload["ticket"].(string); !strings.HasPrefix(tk, "tk_") {
			t.Errorf("ticket = %q, want tk_ prefix", tk)
		}
		if gotXFF != "127.0.0.1" {
			t.Errorf("X-Forwarded-For = %q, want 127.0.0.1", gotXFF)
		}
		var typed struct {
			Args []string `json:"args"`
		}
		if err := json.Unmarshal(gotBody, &typed); err != nil {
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
			t.Fatalf("rig (empty args) code = %d, want 0", code)
		}
		if !strings.Contains(string(gotBody), `"args":[]`) {
			t.Errorf("empty args body = %s, want \"args\":[]", string(gotBody))
		}
	}

	// 200 OK with X-Exit-Code trailer overrides exit code.
	{
		mode.Store("ok-trailer")
		out, errOut, code := runSSH(t, cl, "check")
		if code != 3 || out != "partial stdout\n" || errOut != "" {
			t.Errorf("rig 200 trailer = (%d, %q, %q), want (3, %q, \"\")", code, out, errOut, "partial stdout\n")
		}
	}

	// 400 Bad Request -> stderr, exit 2.
	{
		mode.Store("bad-request")
		out, errOut, code := runSSH(t, cl, "--bogus")
		if code != 2 || out != "" || errOut != "bad args\n" {
			t.Errorf("rig 400 = (%d, %q, %q), want (2, \"\", %q)", code, out, errOut, "bad args\n")
		}
	}

	// 402 Payment Required -> stderr, exit 1.
	{
		mode.Store("payment-required")
		out, errOut, code := runSSH(t, cl, "launch")
		if code != 1 || out != "" || errOut != "payment required\n" {
			t.Errorf("rig 402 = (%d, %q, %q), want (1, \"\", %q)", code, out, errOut, "payment required\n")
		}
	}

	// 500 Internal Server Error -> stderr, exit 1.
	{
		mode.Store("internal-error")
		out, errOut, code := runSSH(t, cl, "status")
		if code != 1 || out != "" || errOut != "upstream exploded\n" {
			t.Errorf("rig 500 = (%d, %q, %q), want (1, \"\", %q)", code, out, errOut, "upstream exploded\n")
		}
	}

	// 200 OK truncated mid-stream -> exit 1 with generic error, no upstream URL leak.
	{
		mode.Store("mid-stream-eof")
		out, errOut, code := runSSH(t, cl, "logs")
		if code != 1 || out != "partial" || !strings.Contains(errOut, "rig stream interrupted") {
			t.Errorf("rig mid-stream EOF = (%d, %q, %q), want (1, %q, stderr containing %q)", code, out, errOut, "partial", "rig stream interrupted")
		}
		if strings.Contains(errOut, upstream.URL) {
			t.Errorf("mid-stream EOF stderr leaked upstream URL: %q", errOut)
		}
	}

	// Trailing slash in RigUpstream still posts to /v1/exec with valid Ed25519 signature.
	{
		mode.Store("ok")
		sSlash := newSSHTestServer(t, Config{
			RigUpstream: upstream.URL + "/",
		})
		slashPub := sshHostEd25519PublicKey(t, sSlash)
		addrSlash := listenSSHTest(t, sSlash, false).Addr().String()
		slashSigner, slashKey := mintSigner(t)
		if _, err := sSlash.Mesh.Store.CreateRoom(slashKey); err != nil {
			t.Fatal(err)
		}
		clSlash := dialSSHAs(t, addrSlash, rigUser, slashSigner)
		out, errOut, code := runSSH(t, clSlash, "status")
		if code != 0 || out != "rig stdout\n" || errOut != "" {
			t.Fatalf("rig with trailing slash = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "rig stdout\n")
		}
		if gotPath != "/v1/exec" {
			t.Errorf("trailing slash path = %q, want /v1/exec", gotPath)
		}
		verifyRigEd25519Signature(t, slashPub, http.MethodPost, "/v1/exec", gotTS, gotBody, gotSig)
	}

	// Missing rigSigner fails closed without contacting upstream.
	{
		sNoKey := newSSHTestServer(t, Config{
			RigUpstream: upstream.URL,
		})
		sNoKey.rigSigner = nil
		addrNoKey := listenSSHTest(t, sNoKey, false).Addr().String()
		noKeySigner, noKeyPub := mintSigner(t)
		if _, err := sNoKey.Mesh.Store.CreateRoom(noKeyPub); err != nil {
			t.Fatal(err)
		}
		beforeHits := hits.Load()
		clNoKey := dialSSHAs(t, addrNoKey, rigUser, noKeySigner)
		out, errOut, code := runSSH(t, clNoKey, "status")
		if code != 1 || out != "" || !strings.Contains(errOut, "rig service unavailable") {
			t.Errorf("rig without signer = (%d, %q, %q), want (1, \"\", stderr containing %q)", code, out, errOut, "rig service unavailable")
		}
		if hits.Load() != beforeHits {
			t.Errorf("rig without signer contacted upstream (%d -> %d)", beforeHits, hits.Load())
		}
	}
}

func TestRigSSHTransportError(t *testing.T) {
	t.Parallel()
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	s := newSSHTestServer(t, Config{
		RigUpstream: deadURL,
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
		t.Fatal(err)
	}
	cl := dialSSHAs(t, addr, rigUser, sshSigner)

	out, errOut, code := runSSH(t, cl, "status")
	if code != 1 || out != "" || errOut == "" {
		t.Fatalf("rig transport error = (%d, %q, %q), want exit 1 with stderr", code, out, errOut)
	}
	if strings.Contains(errOut, deadURL) {
		t.Errorf("stderr leaked upstream URL: %q", errOut)
	}
}
