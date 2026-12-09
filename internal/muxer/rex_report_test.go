package muxer

import (
	"context"
	"encoding/binary"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"

	"tunn.sh/internal/muxer/muxertest"
)

// TestIsBareTerminalReport pins which writes count as a terminal REPORT (an
// answer an engine emits on its own) versus user input: reports must not claim
// block ownership, keys and pastes must.
func TestIsBareTerminalReport(t *testing.T) {
	t.Parallel()

	reports := []string{
		"\x1b[I",                           // focus in
		"\x1b[O",                           // focus out
		"\x1b[?62;4;22c",                   // DA1
		"\x1b[>1;95;0c",                    // DA2
		"\x1b[>0;10;1q",                    // XTVERSION answer
		"\x1b[?2026;1$y",                   // DECRPM (synchronized output)
		"\x1b[?2026;2$y",                   // DECRPM (not recognized)
		"\x1b[?1;2u",                       // kitty keyboard flags
		"\x1b[12;40R",                      // cursor position report
		"\x1b[8;40;120t",                   // XTWINOPS text-area size
		"\x1b[4;800;1200t",                 // XTWINOPS window pixel size
		"\x1b[0n",                          // DSR status ok
		"\x1b]11;rgb:1616/1616/1616\x07",   // OSC background colour (BEL)
		"\x1b]10;rgb:dddd/dddd/dddd\x1b\\", // OSC foreground colour (ST)
		"\x1b[?62;4;22c\x1b[I\x1b[0n",      // several answers in one write
	}
	for _, p := range reports {
		if !isBareTerminalReport([]byte(p)) {
			t.Errorf("isBareTerminalReport(%q) = false, want true", p)
		}
	}

	inputs := []string{
		"a",
		"\r",
		"ls\r",
		"\x04",
		"\x1b[A",                  // arrow up
		"\x1b[1;5C",               // ctrl+right
		"\x1b[3~",                 // delete
		"\x1bOP",                  // F1 (SS3)
		"\x1bx",                   // alt+x
		"\x1b[200~hello\x1b[201~", // bracketed paste
		"\x1b[<35;10;5M",          // mouse report: a real click
		"\x1b[?62;4;22ck",         // an answer glued to a key
		"\x1b",
		"\x1b[",
		"\x1b[?62",
		"",
	}
	for _, p := range inputs {
		if isBareTerminalReport([]byte(p)) {
			t.Errorf("isBareTerminalReport(%q) = true, want false", p)
		}
	}
}

// TestRexStreamReportWriteDoesNotClaimOwnership pins the ownership rule for
// answer writes: while another client owns the block, a bare terminal report is
// forwarded but must not take ownership — a program re-asks its queries after a
// resize, so two attached clients answering them would hand the shared terminal
// size back and forth. Real input still claims it.
func TestRexStreamReportWriteDoesNotClaimOwnership(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell", Owner: "client:desktop"},
		},
	})

	const testNonce uint64 = 5150
	done := make(chan struct{})
	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		welcome := make([]byte, 32)
		welcome[0] = 0x81
		binary.LittleEndian.PutUint64(welcome[24:32], testNonce)
		_ = c.Write(ctx, websocket.MessageBinary, welcome)

		snap := make([]byte, 20)
		copy(snap[:8], rexSnapshotMagic)
		binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
		binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
		initAPC := "\x1b_rex1;" + strconv.FormatUint(testNonce, 10) +
			";{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"client:desktop\"}\x1b\\"
		_ = c.Write(ctx, websocket.MessageBinary, append(snap, initAPC...))
		<-done
	})
	defer close(done)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	select {
	case <-stream.initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("initDone did not close after GHOSTSNP FINISH + resize APC")
	}

	if stream.isOwning() {
		t.Fatal("owning = true while client:desktop owns block:1, want false")
	}

	// A size report is forwarded, but it must not hand the block to this client.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("\x1b[8;40;120t")); err != nil {
		t.Fatalf("report Write: %v", err)
	}
	calls := fs.RecordedCalls()
	forwarded := false
	for _, c := range calls {
		if c.Method == "session.own_block" {
			t.Fatalf("a bare terminal report claimed ownership; calls=%v", calls)
		}
		if c.Method == "com.superlogical.terminal.write" {
			forwarded = true
		}
	}
	if !forwarded {
		t.Fatalf("report write was not forwarded; calls=%v", calls)
	}
	if stream.isOwning() {
		t.Fatal("owning = true after a report write, want false")
	}

	// Real input still claims ownership.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("input Write: %v", err)
	}
	took := false
	for _, c := range fs.RecordedCalls() {
		if c.Method == "session.own_block" && c.Payload["mode"] == "take" {
			took = true
		}
	}
	if !took {
		t.Fatalf("real input did not claim ownership; calls=%v", fs.RecordedCalls())
	}
}
