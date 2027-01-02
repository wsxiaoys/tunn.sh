//go:build unix

package node

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/pkg/ext"
)

func startTestExtHostSocket(t *testing.T, opts ext.HostOptions) (*ext.Host, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "nodeext-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	host := ext.NewHost(opts)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ext", host.HandleRegister)
	mux.HandleFunc("/ext/", host.ServeExt)
	srv := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = host.Close()
		_ = srv.Close()
		_ = ln.Close()
		<-done
	})
	return host, sock
}

func TestSSHDirectStreamLocalExtProxyXTunnHeadersAndUnifiedStatus(t *testing.T) {
	t.Parallel()
	host, sock := startTestExtHostSocket(t, ext.HostOptions{})

	connected := make(chan struct{}, 1)
	client := ext.NewClient(ext.ClientConfig{
		Name:        "app",
		Meta:        json.RawMessage(`{"cap":"mux"}`),
		SocketPath:  sock,
		OnConnected: func() { connected <- struct{}{} },
	})
	client.HandleHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"path": r.URL.Path,
			"key":  r.Header.Get("X-Tunn-Key"),
			"name": r.Header.Get("X-Tunn-Name"),
			"room": r.Header.Get("X-Tunn-Room"),
			"foo":  r.Header.Get("X-Tunn-Foo"),
		})
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.ConnectOnce(ctx) }()
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("ext client did not connect")
	}

	stateDir := t.TempDir()
	srv := newInnerServer(hostKey(t), "")
	srv.stateDir = stateDir
	srv.extHost = host
	srv.setRoom("calm-otter-42")
	srv.status = newStatusWriter(stateDir)
	srv.status.connected(liveStatus{Room: "calm-otter-42", Node: "workstation-a", Relay: "tunn.sh", Since: time.Now().UTC()})

	k := signer(t)
	fp := ssh.FingerprintSHA256(k.PublicKey())
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.PublicKey()))), proto.PeerIdentity{
			Device: "tablet-1",
		}),
	})

	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	httpCl := newStreamLocalHTTPClient(cl, "daemon.sock")

	// 1. Unified GET /v1/status exposes extensions.<name>.{transport,meta}.
	resp, err := httpCl.Get("http://daemon/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	var st DaemonStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if st.Extensions["app"].Transport != ext.TransportYamux || string(st.Extensions["app"].Meta) != `{"cap":"mux"}` {
		t.Fatalf("status.Extensions = %+v", st.Extensions)
	}
	if st.Stats == nil || st.Stats.CPU < -1 || st.Stats.CPU > 100 || st.Stats.Mem < -1 || st.Stats.Mem > 100 || st.Stats.Disk < -1 || st.Stats.Disk > 100 {
		t.Fatalf("status.Stats = %+v, want non-nil in-range *SysStats", st.Stats)
	}

	// 2. /ext/app/* strips spoofed X-Tunn-* (including Connection hop-by-hop trick) and injects verified headers.
	req, _ := http.NewRequest(http.MethodGet, "http://daemon/ext/app/v1/whoami", nil)
	req.Header.Set("Connection", "keep-alive, X-Tunn-Key, X-Tunn-Name")
	req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
	req.Header.Set("X-Tunn-Name", "evil")
	req.Header.Set("X-Tunn-Room", "wrong-room")
	req.Header.Set("X-Tunn-Foo", "bar")
	resp, err = httpCl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK ||
		got["path"] != "/v1/whoami" ||
		got["key"] != fp ||
		got["name"] != "tablet-1" ||
		got["room"] != "calm-otter-42" ||
		got["foo"] != "" {
		t.Fatalf("proxied /ext/app/v1/whoami = (%d, %+v), want key=%s name=tablet-1 room=calm-otter-42 foo=empty", resp.StatusCode, got, fp)
	}

	// 3. /ext/app/_shell is hard-blocked with 404 even over SSH.
	resp, err = httpCl.Get("http://daemon/ext/app/_shell")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /ext/app/_shell = %d, want 404", resp.StatusCode)
	}

	// 4. Unregistered /ext/missing/* returns 503 ext_unavailable.
	resp, err = httpCl.Get("http://daemon/ext/missing/v1/test")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /ext/missing/v1/test = %d, want 503", resp.StatusCode)
	}
}

func TestUplinkPresenceSealCache413TypeKeysAndOfflineCrashAntiGhost(t *testing.T) {
	t.Parallel()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostPubSSH, err := ssh.NewPublicKey(hostPriv.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPubSSH)))

	recipPub, recipPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	recipSSH, _ := ssh.NewPublicKey(recipPub)
	recipFP := ssh.FingerprintSHA256(recipSSH)

	uplink := NewUplinkHub()
	uplink.SetHostPriv(hostPriv)
	uplink.SetRoom("calm-otter-42", "workstation-a")
	uplink.SetRecipients(map[string]proto.RecipientKey{
		recipFP: proto.Ed25519Recipient(recipPub),
	})

	host, sock := startTestExtHostSocket(t, ext.HostOptions{
		OnConnect:    uplink.OnExtConnect,
		OnDisconnect: uplink.OnExtDisconnect,
	})
	uplink.SetExtHost(host)

	events := make(chan ext.Event, 16)
	connected := make(chan struct{}, 1)
	extClient := ext.NewClient(ext.ClientConfig{
		Name:        "app",
		SocketPath:  sock,
		OnConnected: func() { connected <- struct{}{} },
	})
	extClient.OnEvent(func(_ context.Context, ev ext.Event) {
		events <- ev
	})
	extCtx, extCancel := context.WithCancel(context.Background())
	defer extCancel()
	go func() { _ = extClient.ConnectOnce(extCtx) }()
	<-connected

	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/presence/{key}", uplink.HandlePresence)
	handler := WithUnixSocketContext(mux)

	putPresence := func(key string, req ext.PresenceUpdateRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPut, "http://daemon/v1/presence/"+key, bytes.NewReader(b))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}

	// 1. Offline PUT caches and returns 202 even when ctrl == nil and liveCounts == false.
	initPayload := []byte(`{"agents":[{"tab":"t1","state":"working"}]}`)
	clearPayload := []byte(`{"agents":[]}`)
	rec := putPresence("agents", ext.PresenceUpdateRequest{
		Ext:                    "app",
		PayloadB64:             base64.StdEncoding.EncodeToString(initPayload),
		OnDisconnectPayloadB64: base64.StdEncoding.EncodeToString(clearPayload),
		Counters:               map[string]uint8{"working": 1},
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("offline PUT /v1/presence/agents = %d (%s), want 202", rec.Code, rec.Body.String())
	}

	// 2. Oversized PUT returns 413 with max_payload_bytes.
	bigRec := putPresence("agents", ext.PresenceUpdateRequest{
		Ext:        "app",
		PayloadB64: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 7000)),
	})
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT = %d (%s), want 413", bigRec.Code, bigRec.Body.String())
	}
	var budgetResp struct {
		MaxPayloadBytes int `json:"max_payload_bytes"`
	}
	if err := json.Unmarshal(bigRec.Body.Bytes(), &budgetResp); err != nil || budgetResp.MaxPayloadBytes <= 0 {
		t.Fatalf("413 body = %s, want positive max_payload_bytes", bigRec.Body.String())
	}

	// 3. Attach relay ctrl (liveCounts=false): immediately seals & publishes cached slot without Counters,
	//    and pushes uplink_state connected=true to extension.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	srvConn := proto.NewConn(c1)
	cliConn := proto.NewConn(c2)
	received := make(chan proto.Msg, 16)
	go func() {
		for {
			m, err := srvConn.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()

	uplink.SetControl(cliConn)

	select {
	case m := <-received:
		if m.Type != proto.TypePresence || m.Key != "agents" || m.Seq != 1 || m.Blob == nil || m.Counters != nil {
			t.Fatalf("initial published msg = %+v", m)
		}
		plain, ok := proto.OpenPresenceBlob(*m.Blob, "calm-otter-42", hostKeyLine, recipPriv.Seed())
		if !ok || !bytes.Equal(plain, initPayload) {
			t.Fatalf("OpenPresenceBlob = (%q, %v), want %q", plain, ok, initPayload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cached presence publish on connect")
	}

	// Verify uplink_state connected=true event arrives on /_events.
	sawConnected := false
	deadline := time.After(3 * time.Second)
	for !sawConnected {
		select {
		case ev := <-events:
			if ev.Type == ext.EventUplinkState && ev.Connected && ev.Room == "calm-otter-42" && ev.Node == "workstation-a" {
				sawConnected = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for uplink_state connected=true event")
		}
	}

	// 4. Flipping liveCounts=true republishes cached slot WITH Counters and incremented seq.
	uplink.SetLiveCounts(true)
	select {
	case m := <-received:
		if m.Type != proto.TypePresence || m.Seq != 2 || m.Counters == nil || (*m.Counters)["working"] != 1 {
			t.Fatalf("liveCounts flip msg = %+v, want seq=2 working=1", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for liveCounts republish")
	}

	// 5. TypeKeys recipient growth re-seals; if recipients push cached payload past 8 KiB,
	//    tunn emits presence_budget event to extension.
	nearLimitPayload := bytes.Repeat([]byte("a"), budgetResp.MaxPayloadBytes-10)
	rec2 := putPresence("agents", ext.PresenceUpdateRequest{
		Ext:                    "app",
		PayloadB64:             base64.StdEncoding.EncodeToString(nearLimitPayload),
		OnDisconnectPayloadB64: base64.StdEncoding.EncodeToString(clearPayload),
		Counters:               map[string]uint8{"working": 2},
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("near-limit PUT = %d (%s), want 200", rec2.Code, rec2.Body.String())
	}
	<-received // consume seq=3

	// Add a second P-256 recipient so nearLimitPayload now exceeds 8 KiB.
	p256Priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uplink.SetRecipients(map[string]proto.RecipientKey{
		recipFP:        proto.Ed25519Recipient(recipPub),
		"SHA256:p256b": proto.P256Recipient(p256Priv.PublicKey()),
	})
	sawBudget := false
	deadline = time.After(3 * time.Second)
	for !sawBudget {
		select {
		case ev := <-events:
			if ev.Type == ext.EventPresenceBudget && ev.Key == "agents" && ev.MaxPayloadBytes < len(nearLimitPayload) {
				sawBudget = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for presence_budget event after recipient growth")
		}
	}

	// 6. Anti-ghost offline crash clearing:
	//    Disconnect relay (ctrl == nil), THEN crash/disconnect extension,
	//    THEN reconnect relay -> MUST publish on_disconnect_payload with nil counters (NEVER pre-crash payload).
	uplink.SetRecipients(map[string]proto.RecipientKey{
		recipFP: proto.Ed25519Recipient(recipPub),
	})
	// Drain any republish from shrinking recipients.
	select {
	case <-received:
	case <-time.After(time.Second):
	}

	uplink.SetControl(nil)
	extCancel()
	// Wait until host deregisters "app" and invokes OnExtDisconnect.
	eventually(t, 3*time.Second, "app disconnected", func() bool {
		return !host.HasYamux("app")
	})

	// Reconnect relay -> must publish clearPayload with Counters == nil!
	uplink.SetControl(cliConn)
	select {
	case m := <-received:
		if m.Type != proto.TypePresence || m.Key != "agents" || m.Blob == nil || m.Counters != nil {
			t.Fatalf("post-crash reconnect msg = %+v, want clear payload with nil counters", m)
		}
		plain, ok := proto.OpenPresenceBlob(*m.Blob, "calm-otter-42", hostKeyLine, recipPriv.Seed())
		if !ok || !bytes.Equal(plain, clearPayload) {
			t.Fatalf("post-crash OpenPresenceBlob = (%q, %v), want clear payload %q", plain, ok, clearPayload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for anti-ghost clear publish on reconnect")
	}
}

func TestUplinkPushErrorsAndPendingDismissFlush(t *testing.T) {
	t.Parallel()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostPubSSH, _ := ssh.NewPublicKey(hostPriv.Public())
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPubSSH)))

	recipPub, recipPriv, _ := ed25519.GenerateKey(rand.Reader)
	recipSSH, _ := ssh.NewPublicKey(recipPub)
	recipFP := ssh.FingerprintSHA256(recipSSH)

	uplink := NewUplinkHub()
	uplink.SetHostPriv(hostPriv)
	uplink.SetRoom("calm-otter-42", "workstation-a")
	uplink.SetRecipients(map[string]proto.RecipientKey{
		recipFP: proto.Ed25519Recipient(recipPub),
	})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/push", uplink.HandlePush)
	mux.HandleFunc("DELETE /v1/push/{id}", uplink.HandlePushDismiss)
	handler := WithUnixSocketContext(mux)

	postPush := func(req ext.PushRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "http://daemon/v1/push", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}
	delPush := func(id, roomID string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodDelete, "http://daemon/v1/push/"+id+"?room_id="+roomID, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}

	// 1. Offline POST /v1/push returns 503.
	if rec := postPush(ext.PushRequest{ID: "p1", RoomID: "calm-otter-42", PayloadB64: "e30="}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("offline POST /v1/push = %d, want 503", rec.Code)
	}

	// 2. Offline DELETE queues dismissals (202), ignoring room mismatch (204).
	if rec := delPush("d1", "calm-otter-42"); rec.Code != http.StatusAccepted {
		t.Fatalf("offline DELETE d1 = %d, want 202", rec.Code)
	}
	if rec := delPush("d2", "calm-otter-42"); rec.Code != http.StatusAccepted {
		t.Fatalf("offline DELETE d2 = %d, want 202", rec.Code)
	}
	if rec := delPush("d-wrong", "other-room"); rec.Code != http.StatusNoContent {
		t.Fatalf("room-mismatch DELETE = %d, want 204", rec.Code)
	}

	// 3. Connect relay ctrl: queued dismissals flush immediately!
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	srvConn := proto.NewConn(c1)
	cliConn := proto.NewConn(c2)
	received := make(chan proto.Msg, 16)
	go func() {
		for {
			m, err := srvConn.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()

	uplink.SetControl(cliConn)
	for _, wantID := range []string{"d1", "d2"} {
		select {
		case m := <-received:
			if m.Type != proto.TypePushDismiss || m.Dismiss == nil || m.Dismiss.ID != wantID {
				t.Fatalf("flushed dismiss = %+v, want ID=%s", m, wantID)
			}
			sigBytes, err := base64.StdEncoding.DecodeString(m.Dismiss.Sig)
			if err != nil || !ed25519.Verify(hostPriv.Public().(ed25519.PublicKey), []byte(proto.PushDismissDomainPrefix+"calm-otter-42:"+wantID), sigBytes) {
				t.Fatalf("invalid dismiss signature for %s", wantID)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for flushed dismiss %s", wantID)
		}
	}

	// 4. Online POST /v1/push with wrong room_id -> 409 Conflict.
	if rec := postPush(ext.PushRequest{ID: "p-bad-room", RoomID: "other-room", PayloadB64: "e30="}); rec.Code != http.StatusConflict {
		t.Fatalf("wrong-room POST /v1/push = %d, want 409", rec.Code)
	}

	// 5. Online oversized POST /v1/push -> 413 with max_payload_bytes.
	bigRec := postPush(ext.PushRequest{
		ID:         "p-big",
		RoomID:     "calm-otter-42",
		PayloadB64: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("z"), 7000)),
	})
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST /v1/push = %d, want 413", bigRec.Code)
	}
	var bResp struct {
		MaxPayloadBytes int `json:"max_payload_bytes"`
	}
	if err := json.Unmarshal(bigRec.Body.Bytes(), &bResp); err != nil || bResp.MaxPayloadBytes <= 0 {
		t.Fatalf("413 body = %s", bigRec.Body.String())
	}

	// 6. Valid POST /v1/push returns 200 {"recipients":1}, unqueues matching dismiss, and decrypts via OpenPushEnvelope.
	uplink.mu.Lock()
	uplink.queueDismissLocked("p-live", "calm-otter-42")
	uplink.mu.Unlock()

	pushPayload := []byte(`{"v":1,"msg":"hello opaque push"}`)
	okRec := postPush(ext.PushRequest{
		ID:         "p-live",
		RoomID:     "calm-otter-42",
		PayloadB64: base64.StdEncoding.EncodeToString(pushPayload),
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/push = %d (%s), want 200", okRec.Code, okRec.Body.String())
	}
	var pushResp ext.PushResponse
	if err := json.Unmarshal(okRec.Body.Bytes(), &pushResp); err != nil || pushResp.Recipients != 1 {
		t.Fatalf("pushResp = (%+v, %v), want recipients=1", pushResp, err)
	}
	select {
	case m := <-received:
		if m.Type != proto.TypePush || m.Push == nil || m.Push.ID != "p-live" {
			t.Fatalf("push msg = %+v", m)
		}
		plain, ok := proto.OpenPushEnvelope(*m.Push, "calm-otter-42", hostKeyLine, recipPriv.Seed())
		if !ok || !bytes.Equal(plain, pushPayload) {
			t.Fatalf("OpenPushEnvelope = (%q, %v), want %q", plain, ok, pushPayload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TypePush frame")
	}

	uplink.mu.Lock()
	remDismiss := len(uplink.pendingDismisses)
	uplink.mu.Unlock()
	if remDismiss != 0 {
		t.Fatalf("pendingDismisses not unqueued for p-live: len=%d", remDismiss)
	}

	// Suppress unused import error if needed.
	_ = errors.New
	_ = io.EOF
}

func TestUplinkUpdateKeysKeyCapZeroRecipPushAndConcurrency(t *testing.T) {
	t.Parallel()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostPubSSH, err := ssh.NewPublicKey(hostPriv.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPubSSH)))

	recip1Pub, recip1Priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	recip1SSH, _ := ssh.NewPublicKey(recip1Pub)
	recip1FP := ssh.FingerprintSHA256(recip1SSH)

	recip2Pub, recip2Priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	recip2SSH, _ := ssh.NewPublicKey(recip2Pub)
	recip2FP := ssh.FingerprintSHA256(recip2SSH)

	uplink := NewUplinkHub()
	uplink.SetHostPriv(hostPriv)
	uplink.SetRoom("calm-otter-42", "workstation-a")
	uplink.SetRecipients(map[string]proto.RecipientKey{
		recip1FP: {Ed25519: recip1Pub},
	})

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	srvConn := proto.NewConn(c1)
	cliConn := proto.NewConn(c2)

	received := make(chan proto.Msg, 256)
	go func() {
		for {
			m, rerr := srvConn.Recv()
			if rerr != nil {
				return
			}
			received <- m
		}
	}()

	uplink.SetControl(cliConn)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/presence/{key}", uplink.HandlePresence)
	mux.HandleFunc("/v1/push", uplink.HandlePush)
	handler := WithUnixSocketContext(mux)

	putPresence := func(key string, body ext.PresenceUpdateRequest) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "http://daemon/v1/presence/"+key, bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Seed initial slot with liveCounts=false.
	rec := putPresence("agents", ext.PresenceUpdateRequest{
		Ext:                    "app",
		PayloadB64:             base64.StdEncoding.EncodeToString([]byte(`{"state":"initial"}`)),
		OnDisconnectPayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"state":"offline"}`)),
		Counters:               map[string]uint8{"working": 2},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed PUT = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	select {
	case m := <-received:
		if m.Type != proto.TypePresence || m.Key != "agents" || m.Seq != 1 || m.Counters != nil {
			t.Fatalf("seed msg = %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for seed presence")
	}

	// 2. UpdateKeys toggles BOTH recipients and liveCounts in a single republish.
	uplink.UpdateKeys(map[string]proto.RecipientKey{
		recip1FP: {Ed25519: recip1Pub},
		recip2FP: {Ed25519: recip2Pub},
	}, true)
	select {
	case m := <-received:
		if m.Type != proto.TypePresence || m.Key != "agents" || m.Seq != 2 {
			t.Fatalf("UpdateKeys msg = %+v, want seq=2", m)
		}
		if m.Counters == nil || (*m.Counters)["working"] != 2 {
			t.Fatalf("UpdateKeys counters = %+v, want working=2", m.Counters)
		}
		if len(m.Blob.Keys) != 2 || m.Blob.Keys[recip2FP] == "" {
			t.Fatalf("UpdateKeys blob.Keys = %+v, want both recip1 and recip2", m.Blob.Keys)
		}
		trimmed2 := proto.PresenceBlob{CT: m.Blob.CT, Sig: m.Blob.Sig, Keys: map[string]string{recip2FP: m.Blob.Keys[recip2FP]}}
		plain, ok := proto.OpenPresenceBlob(trimmed2, "calm-otter-42", hostKeyLine, recip2Priv.Seed())
		if !ok || string(plain) != `{"state":"initial"}` {
			t.Fatalf("recip2 OpenPresenceBlob = (%q, %v)", plain, ok)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UpdateKeys republish")
	}
	select {
	case extra := <-received:
		t.Fatalf("UpdateKeys triggered duplicate republish: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// 3. MaxPresenceKeysPerNode cap (agents is slot #1; add 7 more -> 8 total; 9th returns 429).
	for i := 1; i < proto.MaxPresenceKeysPerNode; i++ {
		k := fmt.Sprintf("topic-%d", i)
		r := putPresence(k, ext.PresenceUpdateRequest{
			Ext:        "other",
			PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{}`)),
		})
		if r.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d, want 200", k, r.Code)
		}
		<-received
	}
	if r := putPresence("topic-overflow", ext.PresenceUpdateRequest{
		Ext:        "other",
		PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{}`)),
	}); r.Code != http.StatusTooManyRequests {
		t.Fatalf("9th distinct presence key = %d, want 429", r.Code)
	}
	// Updating an existing key while at the cap still succeeds.
	if r := putPresence("topic-1", ext.PresenceUpdateRequest{
		Ext:        "other",
		PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"v":2}`)),
	}); r.Code != http.StatusOK {
		t.Fatalf("updating existing key at cap = %d, want 200", r.Code)
	}
	<-received
	// Disconnect "other" to clear the extra topics before stress test.
	uplink.OnExtDisconnect("other")

	// 4. Zero-recipient POST /v1/push returns 200 {"recipients":0} and skips wire TypePush.
	uplink.SetRecipients(nil)
	<-received // drain republish for "agents" with 0 recipients
	pushBody, _ := json.Marshal(ext.PushRequest{
		ID:         "push-zero",
		RoomID:     "calm-otter-42",
		PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"msg":"noop"}`)),
	})
	pushReq := httptest.NewRequest(http.MethodPost, "http://daemon/v1/push", bytes.NewReader(pushBody))
	pushRec := httptest.NewRecorder()
	handler.ServeHTTP(pushRec, pushReq)
	if pushRec.Code != http.StatusOK {
		t.Fatalf("zero-recip POST /v1/push = %d, want 200", pushRec.Code)
	}
	var pushResp ext.PushResponse
	if err := json.Unmarshal(pushRec.Body.Bytes(), &pushResp); err != nil || pushResp.Recipients != 0 {
		t.Fatalf("zero-recip pushResp = (%+v, %v), want recipients=0", pushResp, err)
	}
	select {
	case extra := <-received:
		t.Fatalf("zero-recip POST /v1/push unexpectedly sent wire frame: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// 5. Concurrent HandlePresence + SetRecipients + OnExtDisconnect stress (-race):
	//    verify strictly increasing wire seq and anti-ghost final state.
	uplink.SetRecipients(map[string]proto.RecipientKey{
		recip1FP: {Ed25519: recip1Pub},
	})
	<-received // drain republish

	var (
		readerDone = make(chan struct{})
		stopRead   = make(chan struct{})
		lastMu     sync.Mutex
		lastSeq    uint64
		lastMsg    proto.Msg
		seqErr     error
	)
	go func() {
		defer close(readerDone)
		for {
			select {
			case m := <-received:
				if m.Type != proto.TypePresence || m.Key != "agents" {
					continue
				}
				lastMu.Lock()
				if m.Seq <= lastSeq && seqErr == nil {
					seqErr = fmt.Errorf("non-monotonic wire seq: got %d after %d", m.Seq, lastSeq)
				}
				lastSeq = m.Seq
				lastMsg = m
				lastMu.Unlock()
			case <-stopRead:
				for {
					select {
					case m := <-received:
						if m.Type != proto.TypePresence || m.Key != "agents" {
							continue
						}
						lastMu.Lock()
						if m.Seq <= lastSeq && seqErr == nil {
							seqErr = fmt.Errorf("non-monotonic wire seq: got %d after %d", m.Seq, lastSeq)
						}
						lastSeq = m.Seq
						lastMsg = m
						lastMu.Unlock()
					default:
						return
					}
				}
			}
		}
	}()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				_ = putPresence("agents", ext.PresenceUpdateRequest{
					Ext:                    "app",
					PayloadB64:             base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"g":%d,"i":%d}`, gid, i))),
					OnDisconnectPayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"state":"cleared"}`)),
					Counters:               map[string]uint8{"working": 1},
				})
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			if i%2 == 0 {
				uplink.UpdateKeys(map[string]proto.RecipientKey{
					recip1FP: {Ed25519: recip1Pub},
					recip2FP: {Ed25519: recip2Pub},
				}, true)
			} else {
				uplink.UpdateKeys(map[string]proto.RecipientKey{
					recip1FP: {Ed25519: recip1Pub},
				}, false)
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			uplink.OnExtDisconnect("app")
		}
	}()
	wg.Wait()

	// Deterministic final state: put one payload with on_disconnect_payload, then disconnect.
	uplink.UpdateKeys(map[string]proto.RecipientKey{
		recip1FP: {Ed25519: recip1Pub},
	}, true)
	if r := putPresence("agents", ext.PresenceUpdateRequest{
		Ext:                    "app",
		PayloadB64:             base64.StdEncoding.EncodeToString([]byte(`{"state":"live"}`)),
		OnDisconnectPayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"state":"cleared"}`)),
		Counters:               map[string]uint8{"working": 3},
	}); r.Code != http.StatusOK {
		t.Fatalf("final pre-disconnect PUT = %d, want 200", r.Code)
	}
	uplink.OnExtDisconnect("app")

	// Wait until the reader sees the cleared payload, then stop it.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		lastMu.Lock()
		m := lastMsg
		lastMu.Unlock()
		if m.Blob != nil && m.Counters == nil {
			if plain, ok := proto.OpenPresenceBlob(*m.Blob, "calm-otter-42", hostKeyLine, recip1Priv.Seed()); ok && string(plain) == `{"state":"cleared"}` {
				break
			}
		}
		<-time.After(10 * time.Millisecond)
	}
	close(stopRead)
	<-readerDone

	lastMu.Lock()
	gotErr := seqErr
	finalMsg := lastMsg
	lastMu.Unlock()
	if gotErr != nil {
		t.Fatal(gotErr)
	}
	if finalMsg.Blob == nil || finalMsg.Counters != nil {
		t.Fatalf("final msg after disconnect = %+v, want cleared blob with nil counters", finalMsg)
	}
	plain, ok := proto.OpenPresenceBlob(*finalMsg.Blob, "calm-otter-42", hostKeyLine, recip1Priv.Seed())
	if !ok || string(plain) != `{"state":"cleared"}` {
		t.Fatalf("final decrypted payload = (%q, %v), want %q", plain, ok, `{"state":"cleared"}`)
	}
}

func newStreamLocalHTTPClient(cl *ssh.Client, socketPath string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				payload := ssh.Marshal(&directStreamLocal{SocketPath: socketPath})
				ch, reqs, err := cl.OpenChannel("direct-streamlocal@openssh.com", payload)
				if err != nil {
					return nil, err
				}
				go ssh.DiscardRequests(reqs)
				return newChannelConn(ch, nil), nil
			},
			DisableKeepAlives: true,
		},
	}
}
