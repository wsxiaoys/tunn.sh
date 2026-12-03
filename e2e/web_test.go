package e2e

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/webclient"
	"tunn.sh/internal/webproto"
)

const webOrigin = "http://e2e.test"

// browser is the room's paired browser ("chrome-e2e"), as the page would be.
func (m *mesh) browser() webclient.Device {
	m.t.Helper()
	b, err := os.ReadFile(filepath.Join(m.dir, "browser"))
	if err != nil {
		m.t.Fatal(err)
	}
	k, err := gossh.ParseRawPrivateKey(b)
	if err != nil {
		m.t.Fatal(err)
	}
	return webclient.Device{Key: *k.(*ed25519.PrivateKey), Relay: fmt.Sprintf("ws://127.0.0.1:%d", m.web), Origin: webOrigin}
}

// The browser path end to end with real binaries: a
// paired browser signs in, sees the room live, and runs a command in a
// Noise web terminal on a node — and the same key also works at the SSH
// door's client surface, as a paired app's would.
func TestBrowser(t *testing.T) {
	m := newMesh(t)
	m.connect("gpu")
	d := m.browser()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ctl, err := d.Connect(ctx, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	if ctl.Room != "test-room-01" || ctl.Name != "chrome-e2e" {
		t.Fatalf("welcome: %+v", ctl)
	}
	node := func(snap webproto.Msg, name string) webproto.Node {
		for _, n := range snap.Nodes {
			if n.Name == name {
				return n
			}
		}
		t.Fatalf("no node %s in %+v", name, snap)
		return webproto.Node{}
	}
	snap, err := ctl.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gpu := node(snap, "gpu")
	if !gpu.Online || gpu.HostKey == "" || !strings.Contains(strings.Join(gpu.Streams, ","), "web") || snap.Jump != "tunn.sh" {
		t.Fatalf("gpu: %+v (jump %q)", gpu, snap.Jump)
	}
	if mac := node(snap, "mac"); mac.Online {
		t.Fatalf("mac should be offline: %+v", mac)
	}

	// Presence is pushed.
	m.connect("mac")
	for {
		snap, err = ctl.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if node(snap, "mac").Online {
			break
		}
	}

	// Web terminal: Noise to the node's host key, PTY, exit code.
	term, err := d.Open(ctx, "gpu", gpu.HostKey, webproto.Size{Cols: 90, Rows: 20})
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	var out strings.Builder
	code, exited := 0, false
	// next waits up to d for a frame; ok=false on timeout.
	next := func(d time.Duration) (webclient.Frame, bool) {
		select {
		case f, open := <-term.Frames:
			if !open {
				t.Fatalf("terminal closed (output %q)", out.String())
			}
			return f, true
		case <-time.After(d):
			return webclient.Frame{}, false
		}
	}
	// Type once the shell is up (input typed earlier may be discarded).
	if f, ok := next(20 * time.Second); !ok {
		t.Fatal("no prompt")
	} else {
		out.Write(f.Payload)
	}
	for {
		f, ok := next(300 * time.Millisecond)
		if !ok {
			break
		}
		out.Write(f.Payload)
	}
	term.WriteFrame(webproto.FrameData, []byte("stty size; echo WEB$((40+2)); exit 5\n"))
	for !exited {
		f, ok := next(20 * time.Second)
		if !ok {
			t.Fatalf("timeout (output %q)", out.String())
		}
		switch f.Type {
		case webproto.FrameData:
			out.Write(f.Payload)
		case webproto.FrameExit:
			code, _ = webproto.DecodeExit(f.Payload)
			exited = true
		}
	}
	if !strings.Contains(out.String(), "WEB42") || !strings.Contains(out.String(), "20 90") || code != 5 {
		t.Fatalf("terminal: code %d output %q", code, out.String())
	}

	// A wrong pinned host key fails the handshake.
	other := strings.Fields(m.pub["mac"])[0] + " " + strings.Fields(m.pub["mac"])[1]
	if _, err := d.Open(ctx, "gpu", other, webproto.Size{Cols: 80, Rows: 24}); err == nil {
		t.Fatal("terminal opened with a wrong pinned host key")
	}

	// The paired app uses the SSH front door's client surface: the TUI, info,
	// and ssh -J to a node (the node authorizes the app's key). The node and
	// onboarding commands are refused.
	if r := m.run("browser", "ssh", "", host, "info", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"gpu"`) {
		t.Fatalf("device info --json: %+v", r)
	}
	if r := m.run("browser", "ssh", "", "-J", host, "node+gpu", "echo device-$((40+2))"); r.code != 0 || r.stdout != "device-42\n" {
		t.Fatalf("device ssh -J: %+v", r)
	}
	if r := m.run("browser", "ssh", "", host); r.code != 0 || !strings.Contains(r.stdout, "tunn.sh") {
		t.Fatalf("app TUI: %+v", r)
	}
	for _, cmd := range []string{"connect", "skill", "ssh-config"} {
		if r := m.run("browser", "ssh", "", host, cmd); r.code == 0 || !strings.Contains(r.stderr, "this key is a paired app") {
			t.Fatalf("app %s: %+v", cmd, r)
		}
	}

	// Another origin is refused.
	evil := d
	evil.Origin = "https://evil.example"
	if _, err := evil.Connect(ctx, "", "", nil); err == nil {
		t.Fatal("foreign origin accepted")
	}
}
