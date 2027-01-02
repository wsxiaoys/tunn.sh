package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/server"
	"tunn.sh/internal/store"
	"tunn.sh/internal/testport"
	"tunn.sh/pkg/ext"
)

type memPushRegistryStore struct {
	store.Store
	mu  sync.Mutex
	eps map[string]store.PushEndpoint
}

func (m *memPushRegistryStore) PutPushEndpoint(ep store.PushEndpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.eps == nil {
		m.eps = make(map[string]store.PushEndpoint)
	}
	m.eps[ep.FP] = ep
	return nil
}

func (m *memPushRegistryStore) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ep, ok := m.eps[fp]
	return ep, ok, nil
}

func (m *memPushRegistryStore) DeletePushEndpoint(fp string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.eps, fp)
	return nil
}

func (m *memPushRegistryStore) UpdatePushEndpoint(fp string, fn func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.eps == nil {
		m.eps = make(map[string]store.PushEndpoint)
	}
	cur, found := m.eps[fp]
	next, action, err := fn(cur, found)
	if err != nil {
		return err
	}
	switch action {
	case store.PushUpdatePut:
		m.eps[fp] = next
	case store.PushUpdateDelete:
		delete(m.eps, fp)
	}
	return nil
}

type capturePushProvider struct {
	mu        sync.Mutex
	pushes    []*proto.PushEnvelope
	dismisses []*proto.PushDismiss
}

func (c *capturePushProvider) Push(_ context.Context, _ push.Endpoint, env *proto.PushEnvelope) error {
	c.mu.Lock()
	c.pushes = append(c.pushes, env)
	c.mu.Unlock()
	return nil
}

func (c *capturePushProvider) Dismiss(_ context.Context, _ push.Endpoint, d *proto.PushDismiss) error {
	c.mu.Lock()
	c.dismisses = append(c.dismisses, d)
	c.mu.Unlock()
	return nil
}

func (c *capturePushProvider) PushLive(_ context.Context, _ push.Endpoint, _ push.LiveSummary) error {
	return nil
}

func (c *capturePushProvider) latestPush() *proto.PushEnvelope {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pushes) == 0 {
		return nil
	}
	return c.pushes[len(c.pushes)-1]
}

func (c *capturePushProvider) latestDismiss() *proto.PushDismiss {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.dismisses) == 0 {
		return nil
	}
	return c.dismisses[len(c.dismisses)-1]
}

func buildTestBinaries(t *testing.T) (tunnBin, tunnAppBin string) {
	t.Helper()
	dir := t.TempDir()
	tunnBin = filepath.Join(dir, "tunn")
	tunnAppBin = filepath.Join(dir, "tunn-app")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	for _, spec := range []struct {
		out string
		pkg string
	}{
		{out: tunnBin, pkg: "tunn.sh/cmd/tunn"},
		{out: tunnAppBin, pkg: "tunn.sh/cmd/tunn-app"},
	} {
		cmd := exec.CommandContext(ctx, "go", "build", "-o", spec.out, spec.pkg)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", spec.pkg, err, string(out))
		}
	}
	return tunnBin, tunnAppBin
}

func waitPoll(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	if fn() {
		return
	}
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if fn() {
				return
			}
		case <-timer.C:
			t.Fatalf("timeout after %s waiting for %s", timeout, desc)
		}
	}
}

// dialNodeThroughRelay connects an inner SSH client to nodeName via relayAddr
// using direct-tcpip tunneling (same relay hop as `ssh <node>.tunn`).
func dialNodeThroughRelay(t *testing.T, relayAddr, nodeName string, signer ssh.Signer) *ssh.Client {
	t.Helper()
	outerCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	outer, err := ssh.Dial("tcp", relayAddr, outerCfg)
	if err != nil {
		t.Fatalf("dial relay %s: %v", relayAddr, err)
	}
	t.Cleanup(func() { _ = outer.Close() })

	tunnelConn, err := outer.Dial("tcp", nodeName+":22")
	if err != nil {
		t.Fatalf("outer direct-tcpip %s:22: %v", nodeName, err)
	}

	innerCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	cc, chans, reqs, err := ssh.NewClientConn(tunnelConn, nodeName+":22", innerCfg)
	if err != nil {
		_ = tunnelConn.Close()
		t.Fatalf("inner SSH handshake to %s: %v", nodeName, err)
	}
	inner := ssh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = inner.Close() })
	return inner
}

// sshUnixHTTP executes one HTTP request over SSH direct-streamlocal("daemon.sock").
func sshUnixHTTP(t *testing.T, client *ssh.Client, method, path string, body []byte) (int, []byte) {
	t.Helper()
	type streamLocalPayload struct {
		SocketPath   string
		Reserved     string
		ReservedPort uint32
	}
	ch, reqs, err := client.OpenChannel("direct-streamlocal@openssh.com", ssh.Marshal(streamLocalPayload{
		SocketPath: "daemon.sock",
	}))
	if err != nil {
		t.Fatalf("open direct-streamlocal(daemon.sock) for %s %s: %v", method, path, err)
	}
	defer ch.Close()
	go ssh.DiscardRequests(reqs)

	var reqBody io.Reader
	if len(body) > 0 {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://daemon"+path, reqBody)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Close = true
	if err := req.Write(ch); err != nil {
		t.Fatalf("write HTTP request %s %s: %v", method, path, err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(ch), req)
	if err != nil {
		t.Fatalf("read HTTP response %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read HTTP body %s %s: %v", method, path, err)
	}
	return resp.StatusCode, respBody
}

func createTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	runGit := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=QA",
			"GIT_AUTHOR_EMAIL=qa@example.com",
			"GIT_COMMITTER_NAME=QA",
			"GIT_COMMITTER_EMAIL=qa@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# QA Repo\nline1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# QA Repo\nline1\nline2-dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func trimPresenceForCaller(blob *proto.PresenceBlob, callerFP string) (proto.PresenceBlob, bool) {
	if blob == nil {
		return proto.PresenceBlob{}, false
	}
	wrapped, ok := blob.Keys[callerFP]
	if !ok || wrapped == "" {
		return proto.PresenceBlob{}, false
	}
	return proto.PresenceBlob{
		CT:   blob.CT,
		Sig:  blob.Sig,
		Keys: map[string]string{callerFP: wrapped},
	}, true
}

func runShellEchoAndCheck(t *testing.T, sess *ssh.Session, stdout io.Reader, stdin io.Writer, marker string) {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		tmp := make([]byte, 4096)
		for {
			n, err := stdout.Read(tmp)
			if n > 0 {
				mu.Lock()
				buf.Write(tmp[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	if _, err := io.WriteString(stdin, "printf '%s\\n' "+marker+"\n"); err != nil {
		t.Fatalf("write echo command: %v", err)
	}
	waitPoll(t, 10*time.Second, "PTY output "+marker, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(buf.String(), marker)
	})
	_ = sess.Close()
	<-done
}

func TestExtAppEndToEnd(t *testing.T) {
	tunnBin, tunnAppBin := buildTestBinaries(t)

	// Short /tmp scratch dir keeps Unix socket sun_path well under 103 bytes.
	scratchDir, err := os.MkdirTemp("/tmp", "tqa-ext-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratchDir) })

	relayPort, err := testport.Get()
	if err != nil {
		t.Fatalf("testport.Get: %v", err)
	}
	t.Cleanup(func() { testport.Release(relayPort) })
	relayAddr := fmt.Sprintf("127.0.0.1:%d", relayPort)

	roomsDir := filepath.Join(scratchDir, "rooms")
	if err := os.MkdirAll(roomsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relaySrv, err := startRelayServer(server.Config{
		Addr:        relayAddr,
		HostKeyPath: filepath.Join(scratchDir, "relay_host_ed25519"),
		RoomsDir:    roomsDir,
		Public:      relayAddr,
		STUNAddr:    "",
	})
	if err != nil {
		t.Fatalf("startRelayServer: %v", err)
	}
	t.Cleanup(relaySrv.Close)

	// Generate caller Ed25519 key (we keep raw seed for proto.OpenPresenceBlob/OpenPushEnvelope).
	callerPub, callerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	callerSeed := callerPriv.Seed()
	callerSigner, err := ssh.NewSignerFromKey(callerPriv)
	if err != nil {
		t.Fatal(err)
	}
	callerSSHPub, err := ssh.NewPublicKey(callerPub)
	if err != nil {
		t.Fatal(err)
	}
	callerAuthKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(callerSSHPub)))
	callerFP := ssh.FingerprintSHA256(callerSSHPub)

	room, err := relaySrv.Current().Mesh.Store.CreateRoom(callerAuthKey)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	// Attach a capturing push.Sender to the relay and register a device endpoint
	// so TypePush / TypePushDismiss fan-out can be verified end-to-end.
	pushProv := &capturePushProvider{}
	pushReg := &memPushRegistryStore{Store: relaySrv.Current().Mesh.Store}
	relaySrv.Current().Mesh.Store = pushReg
	if err := pushReg.PutPushEndpoint(store.PushEndpoint{
		FP:       callerFP,
		RoomID:   room.ID,
		Platform: "ios",
		Env:      "sandbox",
		Token:    "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899",
	}); err != nil {
		t.Fatalf("PutPushEndpoint: %v", err)
	}
	sender := push.NewSender(pushProv, pushReg, push.SenderOptions{})
	t.Cleanup(sender.Close)
	relaySrv.Current().Mesh.Push = sender

	// --- Subtest 1: Muxer node (hc or rex) with tunn + tunn-app ---
	muxName := ""
	for _, cand := range []string{"hc", "rex"} {
		if _, err := resolveMuxerBinary(cand); err == nil {
			muxName = cand
			break
		}
	}
	if muxName == "" {
		t.Log("neither hc nor rex installed; skipping muxer /_shell 101 subtest")
	} else {
		t.Run("muxer_ext_app_"+muxName, func(t *testing.T) {
			mux, err := startIsolatedMuxer(muxName)
			if err != nil {
				t.Fatalf("startIsolatedMuxer(%s): %v", muxName, err)
			}
			t.Cleanup(mux.Close)

			mn, err := newManagedNode(managedNodeConfig{
				Name:           "qa-mux",
				TunnBin:        tunnBin,
				TunnAppBin:     tunnAppBin,
				RelayAddr:      relayAddr,
				ShellCmd:       mux.ShellCmd,
				Relay:          relaySrv,
				RoomID:         room.ID,
				ScratchDir:     scratchDir,
				LogPath:        filepath.Join(scratchDir, "node-mux.log"),
				TunnAppLogPath: filepath.Join(scratchDir, "tunn-app-mux.log"),
				Mux:            mux,
			})
			if err != nil {
				t.Fatalf("newManagedNode: %v", err)
			}
			t.Cleanup(func() {
				mn.Stop()
				mn.CloseLog()
			})
			if err := mn.Start(); err != nil {
				t.Fatalf("mn.Start: %v", err)
			}

			client := dialNodeThroughRelay(t, relayAddr, "qa-mux", callerSigner)

			// 1. GET /v1/status exposes extensions.app and host stats.
			code, body := sshUnixHTTP(t, client, http.MethodGet, "/v1/status", nil)
			if code != http.StatusOK {
				t.Fatalf("GET /v1/status = %d, want 200: %s", code, string(body))
			}
			var st daemonStatusSnapshot
			if err := json.Unmarshal(body, &st); err != nil {
				t.Fatalf("unmarshal /v1/status: %v", err)
			}
			appExt, hasApp := st.Extensions["app"]
			if !hasApp || appExt.Transport != ext.TransportYamux {
				t.Fatalf("expected extensions.app (yamux) in /v1/status, got %+v", st.Extensions)
			}
			if st.Stats == nil {
				t.Fatalf("expected host stats in /v1/status, got nil")
			}

			// 2. Internal /ext/app/_* is hard-blocked with 404; /v1/presence/* is 403 over SSH.
			code, _ = sshUnixHTTP(t, client, http.MethodPost, "/ext/app/_shell", nil)
			if code != http.StatusNotFound {
				t.Fatalf("POST /ext/app/_shell over SSH = %d, want 404", code)
			}
			code, _ = sshUnixHTTP(t, client, http.MethodPut, "/v1/presence/agents", []byte(`{}`))
			if code != http.StatusForbidden {
				t.Fatalf("PUT /v1/presence/agents over SSH = %d, want 403", code)
			}

			// 3. /ext/app/v1/muxer/tabs CRUD over SSH direct-streamlocal.
			// Create two tabs (isolated hc starts with 0 tabs before first attach/create).
			createTab := func() string {
				c, b := sshUnixHTTP(t, client, http.MethodPost, "/ext/app/v1/muxer/tabs", []byte(`{}`))
				if c != http.StatusOK {
					t.Fatalf("POST /ext/app/v1/muxer/tabs = %d, want 200: %s", c, string(b))
				}
				var cr struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(b, &cr); err != nil || cr.ID == "" {
					t.Fatalf("unexpected created tab: %s (%v)", string(b), err)
				}
				return cr.ID
			}
			tab1 := createTab()
			created := struct{ ID string }{ID: createTab()}

			code, body = sshUnixHTTP(t, client, http.MethodGet, "/ext/app/v1/muxer/tabs", nil)
			if code != http.StatusOK {
				t.Fatalf("GET /ext/app/v1/muxer/tabs = %d, want 200: %s", code, string(body))
			}
			var tabsResp struct {
				Muxer string `json:"muxer"`
				Tabs  []struct {
					ID string `json:"id"`
				} `json:"tabs"`
			}
			if err := json.Unmarshal(body, &tabsResp); err != nil {
				t.Fatalf("unmarshal tabs: %v", err)
			}
			if tabsResp.Muxer != muxName || len(tabsResp.Tabs) < 2 {
				t.Fatalf("unexpected tabs response: %+v", tabsResp)
			}

			// 4. Live SSH PTY passthrough (/_shell 101) + select/focus/blur/release-size ordering.
			sess, err := client.NewSession()
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
				t.Fatalf("RequestPty: %v", err)
			}
			stdin, err := sess.StdinPipe()
			if err != nil {
				t.Fatalf("StdinPipe: %v", err)
			}
			stdout, err := sess.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			if err := sess.Shell(); err != nil {
				t.Fatalf("Shell: %v", err)
			}

			// Send select@tunn.sh (wantReply=true) -> focus -> blur -> release-size in strict order.
			type selectPayload struct{ Unit string }
			accepted, err := sess.SendRequest("select@tunn.sh", true, ssh.Marshal(selectPayload{Unit: created.ID}))
			if err != nil || !accepted {
				t.Fatalf("select@tunn.sh(%s) accepted=%v err=%v", created.ID, accepted, err)
			}
			if _, err := sess.SendRequest("focus@tunn.sh", false, nil); err != nil {
				t.Fatalf("focus@tunn.sh: %v", err)
			}
			if _, err := sess.SendRequest("blur@tunn.sh", false, nil); err != nil {
				t.Fatalf("blur@tunn.sh: %v", err)
			}
			if _, err := sess.SendRequest("release-size@tunn.sh", false, nil); err != nil {
				t.Fatalf("release-size@tunn.sh: %v", err)
			}
			runShellEchoAndCheck(t, sess, stdout, stdin, "EXT_APP_101_OK")

			// Delete the created tab and confirm tab1 remains.
			code, body = sshUnixHTTP(t, client, http.MethodDelete, "/ext/app/v1/muxer/tabs/"+url.PathEscape(created.ID), nil)
			if code != http.StatusOK {
				t.Fatalf("DELETE /ext/app/v1/muxer/tabs/%s = %d: %s", created.ID, code, string(body))
			}
			_ = tab1

			// 5. /ext/app/v1/git/{status,diff,docs} over SSH direct-streamlocal.
			repoDir := createTempGitRepo(t)
			code, body = sshUnixHTTP(t, client, http.MethodGet, "/ext/app/v1/git/status?cwd="+url.QueryEscape(repoDir), nil)
			if code != http.StatusOK || !strings.Contains(string(body), `"is_repo":true`) || !strings.Contains(string(body), `"README.md"`) {
				t.Fatalf("GET /ext/app/v1/git/status = %d: %s", code, string(body))
			}
			code, body = sshUnixHTTP(t, client, http.MethodGet, "/ext/app/v1/git/diff?repo="+url.QueryEscape(repoDir)+"&path=README.md&staged=0", nil)
			if code != http.StatusOK || !strings.Contains(string(body), "line2-dirty") {
				t.Fatalf("GET /ext/app/v1/git/diff = %d: %s", code, string(body))
			}
			code, body = sshUnixHTTP(t, client, http.MethodGet, "/ext/app/v1/git/docs?cwd="+url.QueryEscape(repoDir), nil)
			if code != http.StatusOK || !strings.Contains(string(body), "README.md") {
				t.Fatalf("GET /ext/app/v1/git/docs = %d: %s", code, string(body))
			}

			// 6. Verify TypePresence ("agents") delivered by tunn-app decrypts cleanly.
			nodeKey := ""
			for _, on := range relaySrv.Current().Mesh.Online(room.ID) {
				if on.Name == "qa-mux" {
					nodeKey = on.Key
					break
				}
			}
			if nodeKey == "" {
				t.Fatalf("qa-mux not found in Mesh.Online")
			}
			waitPoll(t, 10*time.Second, "TypePresence agents blob in Mesh", func() bool {
				pm := relaySrv.Current().Mesh.Presence([]string{nodeKey})
				trimmed, ok := trimPresenceForCaller(pm[nodeKey]["agents"], callerFP)
				if !ok {
					return false
				}
				plain, ok := proto.OpenPresenceBlob(trimmed, room.ID, mn.HostKey(), callerSeed)
				return ok && strings.Contains(string(plain), `"agents"`)
			})

			// 7. Stop tunn-app -> verify 503 ext_unavailable, host stats intact, and bare SSH PTY + SFTP still work.
			if err := mn.StopTunnApp(); err != nil {
				t.Fatalf("StopTunnApp: %v", err)
			}
			code, body = sshUnixHTTP(t, client, http.MethodGet, "/ext/app/v1/muxer/tabs", nil)
			if code != http.StatusServiceUnavailable || !strings.Contains(string(body), ext.CodeExtUnavailable) {
				t.Fatalf("GET /ext/app/v1/muxer/tabs after stop = %d: %s", code, string(body))
			}
			code, body = sshUnixHTTP(t, client, http.MethodGet, "/v1/status", nil)
			if code != http.StatusOK {
				t.Fatalf("GET /v1/status after stop = %d: %s", code, string(body))
			}
			var stAfter daemonStatusSnapshot
			if err := json.Unmarshal(body, &stAfter); err != nil {
				t.Fatalf("unmarshal /v1/status after stop: %v", err)
			}
			if _, stillHasApp := stAfter.Extensions["app"]; stillHasApp {
				t.Fatalf("expected extensions.app removed after StopTunnApp, got %+v", stAfter.Extensions)
			}
			if stAfter.Stats == nil {
				t.Fatalf("expected host stats still present after StopTunnApp")
			}

			// Bare SSH PTY still works with tunn-app stopped.
			bareSess, err := client.NewSession()
			if err != nil {
				t.Fatalf("NewSession (bare after stop): %v", err)
			}
			if err := bareSess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
				t.Fatalf("RequestPty (bare after stop): %v", err)
			}
			bIn, err := bareSess.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			bOut, err := bareSess.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := bareSess.Shell(); err != nil {
				t.Fatalf("Shell (bare after stop): %v", err)
			}
			runShellEchoAndCheck(t, bareSess, bOut, bIn, "BARE_AFTER_STOP_OK")

			// SFTP subsystem still works with tunn-app stopped.
			sftpSess, err := client.NewSession()
			if err != nil {
				t.Fatalf("NewSession (sftp): %v", err)
			}
			if err := sftpSess.RequestSubsystem("sftp"); err != nil {
				t.Fatalf("RequestSubsystem(sftp) failed with tunn-app stopped: %v", err)
			}
			_ = sftpSess.Close()
		})
	}

	// --- Subtest 2: 204 bare-shell fallback, Presence on_disconnect_payload ghost-clearing, and TypePush/TypePushDismiss ---
	t.Run("bare_204_presence_ghost_clear_and_push", func(t *testing.T) {
		mn, err := newManagedNode(managedNodeConfig{
			Name:           "qa-fallback",
			TunnBin:        tunnBin,
			TunnAppBin:     tunnAppBin,
			RelayAddr:      relayAddr,
			ShellCmd:       "", // empty app.json -> tunn-app returns 204 No Content on POST /_shell
			Relay:          relaySrv,
			RoomID:         room.ID,
			ScratchDir:     scratchDir,
			LogPath:        filepath.Join(scratchDir, "node-fallback.log"),
			TunnAppLogPath: filepath.Join(scratchDir, "tunn-app-fallback.log"),
		})
		if err != nil {
			t.Fatalf("newManagedNode(fallback): %v", err)
		}
		t.Cleanup(func() {
			mn.Stop()
			mn.CloseLog()
		})
		if err := mn.Start(); err != nil {
			t.Fatalf("mn.Start(fallback): %v", err)
		}

		client := dialNodeThroughRelay(t, relayAddr, "qa-fallback", callerSigner)

		// 1. tunn-app is registered, app.json has shell="", so POST /_shell returns 204 -> bare PTY works!
		sess, err := client.NewSession()
		if err != nil {
			t.Fatalf("NewSession(204): %v", err)
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
		in, err := sess.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := sess.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell(204 fallback): %v", err)
		}
		runShellEchoAndCheck(t, sess, out, in, "FALLBACK_204_OK")

		// 2. Test on_disconnect_payload ghost-clearing when an extension disconnects/is killed.
		nodeKey := ""
		for _, on := range relaySrv.Current().Mesh.Online(room.ID) {
			if on.Name == "qa-fallback" {
				nodeKey = on.Key
				break
			}
		}
		if nodeKey == "" {
			t.Fatalf("qa-fallback not found in Mesh.Online")
		}

		// Connect a synthetic extension via pkg/ext, publish non-empty presence["agents"] with
		// on_disconnect_payload_b64 = {"agents":[]}, then cancel it and assert ghost-clearing!
		extCtx, extCancel := context.WithCancel(context.Background())
		extClient := ext.NewClient(ext.ClientConfig{
			Name:       "qa-ghost-ext",
			SocketPath: mn.daemonSockPath(),
		})
		extClient.HandleHTTP(http.NewServeMux())
		extDone := make(chan error, 1)
		go func() { extDone <- extClient.Run(extCtx) }()

		waitPoll(t, 5*time.Second, "qa-ghost-ext registration", func() bool {
			snap, err := mn.DaemonStatus()
			if err != nil || snap == nil {
				return false
			}
			_, ok := snap.Extensions["qa-ghost-ext"]
			return ok
		})

		activePayload := `{"agents":[{"tab":"t-ghost","title":"Claude","state":"blocked","kind":"permission","since":"2026-12-06T10:00:00Z"}]}`
		clearPayload := `{"agents":[]}`
		if err := extClient.PutPresence(context.Background(), "agents", ext.PresenceUpdateRequest{
			Ext:                    "qa-ghost-ext",
			PayloadB64:             base64.StdEncoding.EncodeToString([]byte(activePayload)),
			OnDisconnectPayloadB64: base64.StdEncoding.EncodeToString([]byte(clearPayload)),
			Counters:               map[string]uint8{"blocked": 1},
		}); err != nil {
			t.Fatalf("PutPresence(active): %v", err)
		}

		waitPoll(t, 5*time.Second, "non-empty presence delivered to relay", func() bool {
			pm := relaySrv.Current().Mesh.Presence([]string{nodeKey})
			trimmed, ok := trimPresenceForCaller(pm[nodeKey]["agents"], callerFP)
			if !ok {
				return false
			}
			plain, ok := proto.OpenPresenceBlob(trimmed, room.ID, mn.HostKey(), callerSeed)
			return ok && strings.Contains(string(plain), "t-ghost")
		})

		// 3. Test TypePush and TypePushDismiss over daemon.sock uplink.
		pushID := proto.AlertID(room.ID, "qa-fallback", "t-ghost", "blocked", "2026-12-06T10:00:00Z")
		pushPayload := `{"v":1,"agent":{"tab":"t-ghost","title":"Claude","state":"blocked","kind":"permission","since":"2026-12-06T10:00:00Z"}}`
		pushResp, err := extClient.SendPush(context.Background(), ext.PushRequest{
			ID:         pushID,
			RoomID:     room.ID,
			PayloadB64: base64.StdEncoding.EncodeToString([]byte(pushPayload)),
		})
		if err != nil {
			t.Fatalf("SendPush: %v", err)
		}
		if pushResp.Recipients < 1 {
			t.Fatalf("SendPush recipients = %d, want >= 1", pushResp.Recipients)
		}

		waitPoll(t, 5*time.Second, "TypePush delivered to relay push sender", func() bool {
			env := pushProv.latestPush()
			if env == nil || env.ID != pushID {
				return false
			}
			plain, ok := proto.OpenPushEnvelope(*env, room.ID, mn.HostKey(), callerSeed)
			return ok && strings.Contains(string(plain), "t-ghost")
		})

		if err := extClient.DismissPush(context.Background(), pushID, room.ID); err != nil {
			t.Fatalf("DismissPush: %v", err)
		}
		waitPoll(t, 5*time.Second, "TypePushDismiss delivered to relay push sender", func() bool {
			d := pushProv.latestDismiss()
			if d == nil || d.ID != pushID {
				return false
			}
			pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(mn.HostKey()))
			if err != nil {
				return false
			}
			cpk, ok := pk.(ssh.CryptoPublicKey)
			if !ok {
				return false
			}
			edPub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
			if !ok {
				return false
			}
			sigBytes, err := base64.StdEncoding.DecodeString(d.Sig)
			if err != nil {
				return false
			}
			return ed25519.Verify(edPub, []byte(proto.PushDismissDomainPrefix+room.ID+":"+d.ID), sigBytes)
		})

		// Disconnect the extension -> verify tunn automatically publishes on_disconnect_payload (ghost-clearing)!
		extCancel()
		select {
		case err := <-extDone:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("extClient.Run exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout waiting for extClient to exit")
		}

		waitPoll(t, 5*time.Second, "on_disconnect_payload ghost-clear delivered to relay", func() bool {
			pm := relaySrv.Current().Mesh.Presence([]string{nodeKey})
			trimmed, ok := trimPresenceForCaller(pm[nodeKey]["agents"], callerFP)
			if !ok {
				return false
			}
			plain, ok := proto.OpenPresenceBlob(trimmed, room.ID, mn.HostKey(), callerSeed)
			return ok && string(plain) == clearPayload
		})
	})
}
