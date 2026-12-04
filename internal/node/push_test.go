package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/pushbox"
	"tunn.sh/internal/webproto"
)

type capturedNotify struct {
	kind string
	msg  proto.NotifyMsg
}

type notifyCollector struct {
	wg    sync.WaitGroup
	mu    sync.Mutex
	items []capturedNotify
}

func (c *notifyCollector) openStream() (net.Conn, error) {
	a, b := net.Pipe()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer b.Close()
		h, err := proto.ReadStreamHeader(b)
		if err != nil {
			return
		}
		msg, err := proto.ReadNotifyLine(b)
		if err != nil {
			return
		}
		c.mu.Lock()
		c.items = append(c.items, capturedNotify{kind: h.Kind, msg: msg})
		c.mu.Unlock()
	}()
	return a, nil
}

func (c *notifyCollector) drain() []capturedNotify {
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]capturedNotify(nil), c.items...)
	c.items = nil
	return out
}

func newTestEd25519Device(t *testing.T, name string) (ed25519.PrivateKey, proto.Device, string, [32]byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))
	xpub, err := pushbox.X25519PublicFromSSHKey(pk)
	if err != nil {
		t.Fatal(err)
	}
	return priv, proto.Device{Name: name, Key: line}, ssh.FingerprintSHA256(pk), xpub
}

// Acceptance: "no fresh heartbeat → send, fresh heartbeat → do not", and the
// box opens for the device's private key while the edge cannot open it.
func TestPushHeartbeatFreshnessAndSealing(t *testing.T) {
	devPriv, dev, fp, xpub := newTestEd25519Device(t, "iphone")
	_, edgePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	col := &notifyCollector{}
	now := time.Unix(1700000000, 0)
	pm := newPushManager(nil)
	pm.syncSend = true
	pm.now = func() time.Time { return now }
	pm.heartbeatTTL = 45 * time.Second
	pm.setDevices([]proto.Device{dev})
	pm.setSession("calm-otter-01", "workstation-a", col.openStream)

	if err := pm.register(fp, dev.Name, xpub, webproto.PushRegister{
		Token: "aabbccdd00112233",
		Prefs: webproto.DefaultAlertPrefs(),
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	// 1. Fresh heartbeat watching w1:t1 (visible=true) → DO NOT send.
	tab1 := "w1:t1"
	pm.heartbeat(fp, webproto.WatchingHeartbeat{Watching: &tab1, Visible: true})
	pm.observeStatus("w1:t1", "agents", &AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow git push?"})
	if got := col.drain(); len(got) != 0 {
		t.Fatalf("fresh watching heartbeat sent %d pushes, want 0", len(got))
	}

	// Reset to working, then let heartbeat go stale (>45s) → SEND.
	pm.observeStatus("w1:t1", "agents", &AgentStatus{State: "working"})
	now = now.Add(60 * time.Second)
	pm.observeStatus("w1:t1", "agents", &AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow git push?"})
	got := col.drain()
	if len(got) != 1 {
		t.Fatalf("stale heartbeat sent %d pushes, want 1", len(got))
	}
	if got[0].kind != proto.StreamNotify {
		t.Fatalf("stream kind = %q, want %q", got[0].kind, proto.StreamNotify)
	}
	if got[0].msg.Op != proto.NotifyOp || got[0].msg.Device != "iphone" || got[0].msg.Token != "aabbccdd00112233" {
		t.Fatalf("notify msg = %+v", got[0].msg)
	}

	// Box opens for the device's private key, and NOT for the edge's key.
	payload, err := pushbox.OpenPayload(devPriv, got[0].msg.Payload)
	if err != nil {
		t.Fatalf("device failed to open sealed box: %v", err)
	}
	if payload.Room != "calm-otter-01" || payload.Node != "workstation-a" ||
		payload.Tab != "w1:t1" || payload.Kind != proto.NotifyKindPermission ||
		payload.Body != "Allow git push?" || payload.TS != now.Unix() {
		t.Fatalf("opened payload = %+v", payload)
	}
	if _, err := pushbox.OpenPayload(edgePriv, got[0].msg.Payload); err == nil {
		t.Fatal("edge key opened sealed box meant for device")
	}

	// 2. Fresh heartbeat with visible=false (app backgrounded) → SEND.
	pm.observeStatus("w1:t1", "agents", &AgentStatus{State: "working"})
	pm.heartbeat(fp, webproto.WatchingHeartbeat{Watching: &tab1, Visible: false})
	pm.observeStatus("w1:t1", "agents", &AgentStatus{State: "blocked", Kind: "question", Msg: "Which branch?"})
	got = col.drain()
	if len(got) != 1 {
		t.Fatalf("backgrounded heartbeat sent %d pushes, want 1", len(got))
	}
	payload, err = pushbox.OpenPayload(devPriv, got[0].msg.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Kind != proto.NotifyKindInput {
		t.Fatalf("question kind mapped to %q, want %q", payload.Kind, proto.NotifyKindInput)
	}
}

// Acceptance: prefs filtering (input / permission / done three ways + error + muted).
func TestPushPrefsFiltering(t *testing.T) {
	devPriv, dev, fp, xpub := newTestEd25519Device(t, "iphone")

	runCase := func(t *testing.T, prefs webproto.AlertPrefs, tabID string, workDur time.Duration, target AgentStatus) []proto.NotifyPayload {
		t.Helper()
		col := &notifyCollector{}
		now := time.Unix(1700000000, 0)
		pm := newPushManager(nil)
		pm.syncSend = true
		pm.now = func() time.Time { return now }
		pm.longTurnThreshold = 30 * time.Second
		pm.setDevices([]proto.Device{dev})
		pm.setSession("r1", "workstation-a", col.openStream)
		if err := pm.register(fp, dev.Name, xpub, webproto.PushRegister{
			Token: "deadbeef",
			Prefs: prefs,
		}); err != nil {
			t.Fatal(err)
		}
		if workDur > 0 {
			pm.observeStatus(tabID, "agents", &AgentStatus{State: "working"})
			now = now.Add(workDur)
		}
		pm.observeStatus(tabID, "agents", &target)
		var out []proto.NotifyPayload
		for _, item := range col.drain() {
			p, err := pushbox.OpenPayload(devPriv, item.msg.Payload)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			out = append(out, p)
		}
		return out
	}

	// input true vs false
	if got := runCase(t, webproto.AlertPrefs{Input: true, Done: webproto.DoneOff}, "t1", 0, AgentStatus{State: "blocked", Kind: "question"}); len(got) != 1 || got[0].Kind != proto.NotifyKindInput {
		t.Fatalf("input=true: got %+v, want 1 input", got)
	}
	if got := runCase(t, webproto.AlertPrefs{Input: false, Permission: true, Done: webproto.DoneAlways}, "t1", 0, AgentStatus{State: "blocked", Kind: "question"}); len(got) != 0 {
		t.Fatalf("input=false: got %+v, want 0", got)
	}

	// permission true vs false
	if got := runCase(t, webproto.AlertPrefs{Permission: true, Done: webproto.DoneOff}, "t1", 0, AgentStatus{State: "blocked", Kind: "permission"}); len(got) != 1 || got[0].Kind != proto.NotifyKindPermission {
		t.Fatalf("permission=true: got %+v, want 1 permission", got)
	}
	if got := runCase(t, webproto.AlertPrefs{Permission: false, Input: true, Done: webproto.DoneAlways}, "t1", 0, AgentStatus{State: "blocked", Kind: "permission"}); len(got) != 0 {
		t.Fatalf("permission=false: got %+v, want 0", got)
	}

	// done: "off"
	if got := runCase(t, webproto.AlertPrefs{Done: webproto.DoneOff}, "t1", 60*time.Second, AgentStatus{State: "done"}); len(got) != 0 {
		t.Fatalf("done=off: got %+v, want 0", got)
	}

	// done: "long" — short turn suppressed, long turn sent
	if got := runCase(t, webproto.AlertPrefs{Done: webproto.DoneLong}, "t1", 5*time.Second, AgentStatus{State: "done"}); len(got) != 0 {
		t.Fatalf("done=long (5s): got %+v, want 0", got)
	}
	if got := runCase(t, webproto.AlertPrefs{Done: webproto.DoneLong}, "t1", 45*time.Second, AgentStatus{State: "done"}); len(got) != 1 || got[0].Kind != proto.NotifyKindDone {
		t.Fatalf("done=long (45s): got %+v, want 1 done", got)
	}

	// done: "always" — even short turn sent
	if got := runCase(t, webproto.AlertPrefs{Done: webproto.DoneAlways}, "t1", 2*time.Second, AgentStatus{State: "done"}); len(got) != 1 || got[0].Kind != proto.NotifyKindDone {
		t.Fatalf("done=always (2s): got %+v, want 1 done", got)
	}

	// error true vs false
	if got := runCase(t, webproto.AlertPrefs{Error: true, Done: webproto.DoneOff}, "t1", 0, AgentStatus{State: "error", Msg: "build failed"}); len(got) != 1 || got[0].Kind != proto.NotifyKindError {
		t.Fatalf("error=true: got %+v, want 1 error", got)
	}
	if got := runCase(t, webproto.AlertPrefs{Error: false, Done: webproto.DoneOff}, "t1", 0, AgentStatus{State: "error", Msg: "build failed"}); len(got) != 0 {
		t.Fatalf("error=false: got %+v, want 0", got)
	}

	// muted tab suppresses all kinds
	if got := runCase(t, webproto.AlertPrefs{Input: true, Permission: true, Error: true, Done: webproto.DoneAlways, Muted: []string{"t1"}}, "t1", 60*time.Second, AgentStatus{State: "blocked", Kind: "permission"}); len(got) != 0 {
		t.Fatalf("muted tab: got %+v, want 0", got)
	}
}

func TestCtrlPushAndHeartbeatEndToEnd(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	devPriv, dev, _, _ := newTestEd25519Device(t, "iphone")
	devSigner, err := ssh.NewSignerFromKey(devPriv)
	if err != nil {
		t.Fatal(err)
	}
	srv.setKeys([]string{dev.Key})
	srv.push.setDevices([]proto.Device{dev})
	col := &notifyCollector{}
	srv.push.syncSend = true
	srv.push.setSession("brisk-raven-07", "workstation-a", col.openStream)

	cl, err := dial(t, srv, devSigner)
	if err != nil {
		t.Fatal(err)
	}
	cc := openCtrl(t, cl)

	// Upload push registration over tunn.ctrl:0.
	regLine, _ := json.Marshal(map[string]any{
		"op":    "push",
		"token": "0123456789abcdef",
		"prefs": webproto.DefaultAlertPrefs(),
	})
	if got := cc.send(t, string(regLine)); got != `{"ok":true}` {
		t.Fatalf("push reply = %q, want ok", got)
	}

	// Send visible=false heartbeat over tunn.ctrl:0.
	if got := cc.send(t, `{"op":"heartbeat","watching":null,"visible":false}`); got != `{"ok":true}` {
		t.Fatalf("heartbeat reply = %q, want ok", got)
	}

	// Trigger an OSC 7501 transition on a plain-shell sniffer wired like session.go.
	sniff := newOscSniffer()
	sniff.onChange = func(st *AgentStatus) { srv.push.observeStatus("", "", st) }
	sniff.Write([]byte("\x1b]7501;state=blocked:kind=permission:msg=QWxsb3cgZ2l0IHB1c2g/\x1b\\"))

	got := col.drain()
	if len(got) != 1 {
		t.Fatalf("got %d notify streams, want 1", len(got))
	}
	p, err := pushbox.OpenPayload(devPriv, got[0].msg.Payload)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if p.Room != "brisk-raven-07" || p.Node != "workstation-a" || p.Kind != proto.NotifyKindPermission || p.Body != "Allow git push?" {
		t.Fatalf("opened payload = %+v", p)
	}

	// Revoking the device key immediately stops future pushes.
	srv.setKeys(nil)
	sniff.Write([]byte("\x1b]7501;state=working\x1b\\\x1b]7501;state=blocked:kind=permission:msg=QWxsb3c/\x1b\\"))
	if got := col.drain(); len(got) != 0 {
		t.Fatalf("revoked device received %d pushes, want 0", len(got))
	}
	_ = fmt.Sprint(dev)
}
