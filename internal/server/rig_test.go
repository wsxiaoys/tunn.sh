package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/store"
)

func TestRigConfigValidation(t *testing.T) {
	t.Parallel()
	newCfg := func(upstream, secret string) Config {
		return Config{
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			Public:      "tunn.sh",
			RigUpstream: upstream,
			RigSecret:   secret,
		}
	}

	t.Run("missing_secret", func(t *testing.T) {
		t.Parallel()
		_, err := New(newCfg("https://rig.example", ""))
		if err == nil || !strings.Contains(err.Error(), "TUNN_RIG_SECRET") {
			t.Fatalf("New(rig without secret) err = %v, want TUNN_RIG_SECRET error", err)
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
			_, err := New(newCfg(bad, "secret"))
			if err == nil || !strings.Contains(err.Error(), "bad rig upstream") {
				t.Fatalf("New(%q) err = %v, want bad rig upstream error", bad, err)
			}
		})
	}

	t.Run("valid_config", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg("https://rig.example", "secret"))
		if err != nil {
			t.Fatalf("New(valid rig config) unexpected err: %v", err)
		}
		_ = s.Close()
	})

	t.Run("trailing_slash_normalized", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg("https://rig.example/", "secret"))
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
			RigSecret:   "test-secret",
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
	cl := dialSSH(t, addr, sshSigner)

	out, errOut, code := runSSH(t, cl, "rig status")
	if code != 2 || out != "" || !strings.Contains(errOut, `unknown command "rig"`) {
		t.Errorf("rig when unconfigured = (%d, %q, %q), want exit 2 unknown command", code, out, errOut)
	}

	helpOut, helpErr, helpCode := runSSH(t, cl, "help")
	if helpCode != 0 || helpErr != "" {
		t.Fatalf("help = (%d, %q, %q), want exit 0", helpCode, helpOut, helpErr)
	}
	if strings.Contains(helpOut, " rig ") {
		t.Errorf("help when unconfigured should omit rig, got:\n%s", helpOut)
	}
}

func TestRigSSHConfigured(t *testing.T) {
	t.Parallel()
	const secret = "rig-hmac-test-secret"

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
		RigSecret:   secret,
	})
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

	// Help lists rig when configured.
	{
		cl := dialSSH(t, addr, sshSigner)
		out, errOut, code := runSSH(t, cl, "help")
		if code != 0 || errOut != "" {
			t.Fatalf("help = (%d, %q, %q), want exit 0", code, out, errOut)
		}
		if !strings.Contains(out, "rig --help") {
			t.Errorf("help when configured missing rig pointer:\n%s", out)
		}
	}

	// Paired app is refused before hitting upstream.
	{
		cl := dialSSH(t, addr, appSigner)
		out, errOut, code := runSSH(t, cl, "rig status")
		if code != 1 || out != "" || !strings.Contains(errOut, "access-only") {
			t.Errorf("paired app rig = (%d, %q, %q), want exit 1 access-only", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("paired app hit upstream (%d times)", hits.Load())
		}
	}

	// Unknown key is refused before hitting upstream.
	{
		cl := dialSSH(t, addr, unknownSigner)
		out, errOut, code := runSSH(t, cl, "rig status")
		if code != 1 || out != "" || !strings.Contains(errOut, "create a room") {
			t.Errorf("unknown key rig = (%d, %q, %q), want exit 1 create a room", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("unknown key hit upstream (%d times)", hits.Load())
		}
	}

	// Node-only key is refused before hitting upstream.
	{
		cl := dialSSH(t, addr, nodeSigner)
		out, errOut, code := runSSH(t, cl, "rig status")
		if code != 1 || out != "" || !strings.Contains(errOut, "ssh device key") {
			t.Errorf("node key rig = (%d, %q, %q), want exit 1 ssh device key", code, out, errOut)
		}
		if hits.Load() != 0 {
			t.Errorf("node key hit upstream (%d times)", hits.Load())
		}
	}

	cl := dialSSH(t, addr, sshSigner)

	// 200 OK with args: verify HMAC signature, headers, and JSON body.
	{
		mode.Store("ok")
		out, errOut, code := runSSH(t, cl, "rig launch --size large")
		if code != 0 || out != "rig stdout\n" || errOut != "" {
			t.Fatalf("rig 200 = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "rig stdout\n")
		}
		if gotPath != "/v1/ssh/exec" {
			t.Errorf("path = %q, want /v1/ssh/exec", gotPath)
		}
		tsInt, err := strconv.ParseInt(gotTS, 10, 64)
		if err != nil {
			t.Fatalf("X-Tunn-Timestamp = %q: %v", gotTS, err)
		}
		if diff := time.Now().Unix() - tsInt; diff < -10 || diff > 10 {
			t.Errorf("X-Tunn-Timestamp %d too far from now", tsInt)
		}
		bodySum := sha256.Sum256(gotBody)
		canonical := "POST\n/v1/ssh/exec\n" + gotTS + "\n" + hex.EncodeToString(bodySum[:])
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(canonical))
		wantSig := "v1=" + hex.EncodeToString(mac.Sum(nil))
		if gotSig != wantSig {
			t.Errorf("X-Tunn-Signature = %q, want %q", gotSig, wantSig)
		}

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
		_, _, code := runSSH(t, cl, "rig")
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
		out, errOut, code := runSSH(t, cl, "rig check")
		if code != 3 || out != "partial stdout\n" || errOut != "" {
			t.Errorf("rig 200 trailer = (%d, %q, %q), want (3, %q, \"\")", code, out, errOut, "partial stdout\n")
		}
	}

	// 400 Bad Request -> stderr, exit 2.
	{
		mode.Store("bad-request")
		out, errOut, code := runSSH(t, cl, "rig --bogus")
		if code != 2 || out != "" || errOut != "bad args\n" {
			t.Errorf("rig 400 = (%d, %q, %q), want (2, \"\", %q)", code, out, errOut, "bad args\n")
		}
	}

	// 402 Payment Required -> stderr, exit 1.
	{
		mode.Store("payment-required")
		out, errOut, code := runSSH(t, cl, "rig launch")
		if code != 1 || out != "" || errOut != "payment required\n" {
			t.Errorf("rig 402 = (%d, %q, %q), want (1, \"\", %q)", code, out, errOut, "payment required\n")
		}
	}

	// 500 Internal Server Error -> stderr, exit 1.
	{
		mode.Store("internal-error")
		out, errOut, code := runSSH(t, cl, "rig status")
		if code != 1 || out != "" || errOut != "upstream exploded\n" {
			t.Errorf("rig 500 = (%d, %q, %q), want (1, \"\", %q)", code, out, errOut, "upstream exploded\n")
		}
	}

	// 200 OK truncated mid-stream -> exit 1 with generic error, no upstream URL leak.
	{
		mode.Store("mid-stream-eof")
		out, errOut, code := runSSH(t, cl, "rig logs")
		if code != 1 || out != "partial" || !strings.Contains(errOut, "rig stream interrupted") {
			t.Errorf("rig mid-stream EOF = (%d, %q, %q), want (1, %q, stderr containing %q)", code, out, errOut, "partial", "rig stream interrupted")
		}
		if strings.Contains(errOut, upstream.URL) || strings.Contains(errOut, secret) {
			t.Errorf("mid-stream EOF stderr leaked upstream URL or secret: %q", errOut)
		}
	}

	// Trailing slash in RigUpstream still posts to /v1/ssh/exec with valid HMAC.
	{
		mode.Store("ok")
		sSlash := newSSHTestServer(t, Config{
			RigUpstream: upstream.URL + "/",
			RigSecret:   secret,
		})
		addrSlash := listenSSHTest(t, sSlash, false).Addr().String()
		slashSigner, slashKey := mintSigner(t)
		if _, err := sSlash.Mesh.Store.CreateRoom(slashKey); err != nil {
			t.Fatal(err)
		}
		clSlash := dialSSH(t, addrSlash, slashSigner)
		out, errOut, code := runSSH(t, clSlash, "rig status")
		if code != 0 || out != "rig stdout\n" || errOut != "" {
			t.Fatalf("rig with trailing slash = (%d, %q, %q), want (0, %q, \"\")", code, out, errOut, "rig stdout\n")
		}
		if gotPath != "/v1/ssh/exec" {
			t.Errorf("trailing slash path = %q, want /v1/ssh/exec", gotPath)
		}
		bodySum := sha256.Sum256(gotBody)
		canonical := "POST\n/v1/ssh/exec\n" + gotTS + "\n" + hex.EncodeToString(bodySum[:])
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(canonical))
		wantSig := "v1=" + hex.EncodeToString(mac.Sum(nil))
		if gotSig != wantSig {
			t.Errorf("trailing slash X-Tunn-Signature = %q, want %q", gotSig, wantSig)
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
		RigSecret:   "super-secret",
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	sshSigner, sshKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
		t.Fatal(err)
	}
	cl := dialSSH(t, addr, sshSigner)

	out, errOut, code := runSSH(t, cl, "rig status")
	if code != 1 || out != "" || errOut == "" {
		t.Fatalf("rig transport error = (%d, %q, %q), want exit 1 with stderr", code, out, errOut)
	}
	if strings.Contains(errOut, deadURL) || strings.Contains(errOut, "super-secret") {
		t.Errorf("stderr leaked upstream URL or secret: %q", errOut)
	}
}
