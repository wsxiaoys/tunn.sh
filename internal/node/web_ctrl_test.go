package node

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

type webCtrlClient struct {
	bs *webproto.ByteStream
	c  net.Conn
	r  *bufio.Reader
}

func openWebCtrl(t *testing.T, sess *yamux.Session) *webCtrlClient {
	t.Helper()
	fc := openMux(t, sess)
	if err := fc.WriteFrame(webproto.FrameCtrl, nil); err != nil {
		t.Fatalf("write FrameCtrl: %v", err)
	}
	bs := &webproto.ByteStream{FC: fc}
	return &webCtrlClient{bs: bs, c: fc.RW.(net.Conn), r: bufio.NewReader(bs)}
}

func (wc *webCtrlClient) send(t *testing.T, req string) string {
	t.Helper()
	_ = wc.c.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := fmt.Fprintf(wc.bs, "%s\n", req); err != nil {
		t.Fatalf("write %q: %v", req, err)
	}
	line, err := wc.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply to %q: %v", req, err)
	}
	return strings.TrimSpace(line)
}

// TestWebCtrlStateAndTab drives the FrameCtrl stream over a web yamux session:
// before a terminal opens it reports bare stats (matching the SSH door), once
// a terminal is running {"op":"state"} returns the same TermState shape and
// cwd, and {"op":"tab","action":"new"} reaches the shared serveCtrl handler.
func TestWebCtrlStateAndTab(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)
	ctrl := openWebCtrl(t, sess)

	// Before any terminal is open: stats present, no cwd/muxer/tabs.
	reply := ctrl.send(t, `{"op":"state"}`)
	var bare TermState
	if err := json.Unmarshal([]byte(reply), &bare); err != nil {
		t.Fatalf("bare state not JSON: %q (%v)", reply, err)
	}
	if bare.Cwd != "" || bare.Muxer != "" || len(bare.Tabs) != 0 {
		t.Fatalf("bare state = %+v, want empty cwd/muxer/tabs", bare)
	}
	// Tab action with no terminal returns an error JSON object.
	tabErr := ctrl.send(t, `{"op":"tab","action":"new"}`)
	var errObj struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(tabErr), &errObj); err != nil || errObj.Error == "" {
		t.Fatalf("tab without terminal = %q, want error object", tabErr)
	}

	// Open the terminal on a sibling yamux stream.
	termStream := openMux(t, sess)
	if err := termStream.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24})); err != nil {
		t.Fatal(err)
	}
	waitPrompt(t, termStream, termStream.RW.(net.Conn))

	want, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	reply = ctrl.send(t, `{"op":"state"}`)
	var st TermState
	if err := json.Unmarshal([]byte(reply), &st); err != nil {
		t.Fatalf("state not JSON: %q (%v)", reply, err)
	}
	for _, v := range []int{st.Stats.CPU, st.Stats.Mem, st.Stats.Disk} {
		if v < -1 || v > 100 {
			t.Errorf("stats out of range: %q", reply)
		}
	}
	if st.Cwd != want {
		t.Errorf("cwd = %q, want %q", st.Cwd, want)
	}
	if st.Muxer != "" || len(st.Tabs) != 0 {
		t.Errorf("plain shell reported muxer %q / %d tabs", st.Muxer, len(st.Tabs))
	}

	// Tab action on a plain shell reaches muxerTabAction and answers cleanly.
	tabReply := ctrl.send(t, `{"op":"tab","action":"new"}`)
	if err := json.Unmarshal([]byte(tabReply), &errObj); err != nil || errObj.Error == "" {
		t.Fatalf("tab on plain shell = %q, want error object", tabReply)
	}
}

// TestWebCtrlHerdrPickBookkeeping proves that selecting a herdr unit over the
// web FrameCtrl stream updates the session's picked unit (so subsequent state
// reports that unit active even when herdr's own pane focus stays on pane 1),
// and that "new" clears the pick again.
func TestWebCtrlHerdrPickBookkeeping(t *testing.T) {
	binDir := t.TempDir()
	fakeHerdr := filepath.Join(binDir, "herdr")
	if err := os.WriteFile(fakeHerdr, []byte("#!/bin/sh\necho ready\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" || len(args) < 2 {
			return nil, os.ErrNotExist
		}
		switch args[0] + " " + args[1] {
		case "tab list":
			return []byte(`{"result":{"tabs":[{"focused":true,"label":"1","tab_id":"w1:t1","workspace_id":"w1"}]}}`), nil
		case "workspace list":
			return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"main"}]}}`), nil
		case "pane list":
			return []byte(`{"result":{"panes":[` +
				`{"focused":true,"foreground_cwd":"/tmp/a","pane_id":"w1:p1","tab_id":"w1:t1"},` +
				`{"focused":false,"foreground_cwd":"/tmp/b","pane_id":"w1:p2","tab_id":"w1:t1"}` +
				`]}}`), nil
		case "tab focus", "tab create":
			return []byte(`{"result":{}}`), nil
		}
		return nil, os.ErrNotExist
	})

	prevHook := herdrUnitTabHook
	herdrUnitTabHook = func(_ context.Context, unit string) string {
		if unit == "w1:p1" || unit == "w1:p2" {
			return "w1:t1"
		}
		return ""
	}
	t.Cleanup(func() { herdrUnitTabHook = prevHook })

	srv := newInnerServer(hostKey(t), fakeHerdr)
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)
	termStream := openMux(t, sess)
	if err := termStream.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24})); err != nil {
		t.Fatal(err)
	}
	// Wait for the fake herdr script to print "ready" so the PTY & term are registered.
	_ = termStream.RW.(net.Conn).SetReadDeadline(time.Now().Add(10 * time.Second))
	var out strings.Builder
	for !strings.Contains(out.String(), "ready") {
		typ, p, err := termStream.ReadFrame()
		if err != nil {
			t.Fatalf("waiting for fake herdr: %v", err)
		}
		if typ == webproto.FrameData {
			out.Write(p)
		}
	}

	ctrl := openWebCtrl(t, sess)

	activeID := func(reply string) string {
		t.Helper()
		var st TermState
		if err := json.Unmarshal([]byte(reply), &st); err != nil {
			t.Fatalf("unmarshal TermState %q: %v", reply, err)
		}
		if st.Muxer != "herdr" {
			t.Fatalf("muxer = %q, want herdr (reply=%s)", st.Muxer, reply)
		}
		for _, tb := range st.Tabs {
			if tb.Active {
				return tb.ID
			}
		}
		t.Fatalf("no active tab in %s", reply)
		return ""
	}

	// Initially herdr's own focus (w1:p1) leads.
	if got := activeID(ctrl.send(t, `{"op":"state"}`)); got != "w1:p1" {
		t.Fatalf("initial active tab = %q, want w1:p1", got)
	}

	// Selecting w1:p2 stores the pick on the webSession so w1:p2 is reported active.
	if got := activeID(ctrl.send(t, `{"op":"tab","action":"select","id":"w1:p2"}`)); got != "w1:p2" {
		t.Fatalf("after select w1:p2, active tab = %q, want w1:p2", got)
	}
	if got := activeID(ctrl.send(t, `{"op":"state"}`)); got != "w1:p2" {
		t.Fatalf("subsequent state active tab = %q, want w1:p2", got)
	}

	// "new" clears the pick so herdr's own focus (w1:p1) leads again.
	if got := activeID(ctrl.send(t, `{"op":"tab","action":"new"}`)); got != "w1:p1" {
		t.Fatalf("after tab new, active tab = %q, want w1:p1", got)
	}
}
