package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/skill"
)

type skillsTestFixture struct {
	s        *Server
	addr     string
	room     string
	device   gossh.Signer
	node     gossh.Signer
	app      gossh.Signer
	stranger gossh.Signer
}

func newSkillsTestFixture(t *testing.T) *skillsTestFixture {
	t.Helper()
	s, addr := startSSHTestServer(t)
	device, deviceKey := mintSigner(t)
	node, nodeKey := mintSigner(t)
	app, appKey := mintSigner(t)
	stranger, _ := mintSigner(t)

	room := mustCreateRoom(t, s, deviceKey)
	mustAddNode(t, s, room.ID, nodeKey, "gpu")
	mustEnrollDevice(t, s, room.ID, appKey, "app-ios")
	return &skillsTestFixture{s: s, addr: addr, room: room.ID, device: device, node: node, app: app, stranger: stranger}
}

func TestSkillsSFTP(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	want := skill.Markdown(f.room, "")

	for _, tc := range []struct {
		name   string
		signer gossh.Signer
	}{
		{"device", f.device},
		{"node", f.node},
		{"app", f.app},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc, err := sftp.NewClient(dialSSHAs(t, f.addr, "skills", tc.signer))
			if err != nil {
				t.Fatalf("sftp.NewClient: %v", err)
			}
			defer sc.Close()

			rootEntries, err := sc.ReadDir("/")
			if err != nil || len(rootEntries) != 1 || rootEntries[0].Name() != "tunn" || !rootEntries[0].IsDir() {
				t.Fatalf("ReadDir(/) = (%+v, %v)", rootEntries, err)
			}
			for _, dir := range []string{"/tunn", "tunn"} {
				entries, err := sc.ReadDir(dir)
				if err != nil || len(entries) != 1 || entries[0].Name() != "SKILL.md" || entries[0].IsDir() || entries[0].Size() != int64(len(want)) {
					t.Fatalf("ReadDir(%q) = (%+v, %v)", dir, entries, err)
				}
			}
			for _, p := range []string{"/", ".", "/tunn", "tunn"} {
				if fi, err := sc.Stat(p); err != nil || !fi.IsDir() {
					t.Errorf("Stat(%q) = (%v, %v); want dir", p, fi, err)
				}
			}
			for _, p := range []string{"/tunn/SKILL.md", "tunn/SKILL.md"} {
				if fi, err := sc.Stat(p); err != nil || fi.IsDir() || fi.Size() != int64(len(want)) {
					t.Errorf("Stat(%q) = (%v, %v)", p, fi, err)
				}
				rf, err := sc.Open(p)
				if err != nil {
					t.Fatalf("Open(%q): %v", p, err)
				}
				b, err := io.ReadAll(rf)
				_ = rf.Close()
				if err != nil || string(b) != want {
					t.Errorf("Open(%q) mismatch: err=%v", p, err)
				}
			}
			if _, err := sc.Stat("tunn/nope.md"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Stat(missing) = %v, want ErrNotExist", err)
			}
			if _, err := sc.Open("nope"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Open(missing) = %v, want ErrNotExist", err)
			}

			// Read-only enforcement.
			for name, err := range map[string]error{
				"Create new":      func() error { _, e := sc.Create("tunn/evil.md"); return e }(),
				"Create existing": func() error { _, e := sc.Create("tunn/SKILL.md"); return e }(),
				"Mkdir":           sc.Mkdir("other"),
				"Remove":          sc.Remove("tunn/SKILL.md"),
				"RemoveDirectory": sc.RemoveDirectory("tunn"),
				"Rename":          sc.Rename("tunn/SKILL.md", "tunn/other.md"),
				"Chmod":           sc.Chmod("tunn/SKILL.md", 0o777),
			} {
				if !os.IsPermission(err) {
					t.Errorf("%s = %v, want permission denied", name, err)
				}
			}
		})
	}

	for _, tc := range []struct {
		name, user, wantStderr string
		signer                 gossh.Signer
	}{
		{"unknown_key", "skills", "not in a room", f.stranger},
		{"wrong_user", "alice", "sftp is only available for skills@", f.device},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, err := dialSSHAs(t, f.addr, tc.user, tc.signer).NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			stderrPipe, err := sess.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := sess.RequestSubsystem("sftp"); err != nil {
				t.Fatalf("RequestSubsystem(sftp): %v", err)
			}
			stderrBytes, _ := io.ReadAll(stderrPipe)
			if err := sess.Wait(); err == nil || !strings.Contains(string(stderrBytes), tc.wantStderr) {
				t.Errorf("sftp %s = (err=%v, stderr=%q), want refusal containing %q", tc.name, err, string(stderrBytes), tc.wantStderr)
			}
		})
	}
}

func runLegacySCP(t *testing.T, c *gossh.Client, cmd string) (files map[string]string, scpErr, stderr string, code int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	sess.Stderr = &errBuf
	if err := sess.Start(cmd); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmd, " -f") || strings.Contains(cmd, "f ") {
		_, _ = stdin.Write([]byte{0})
	}

	files = map[string]string{}
	var dirStack []string
	br := bufio.NewReader(stdout)
	for {
		b, err := br.ReadByte()
		if err != nil {
			break
		}
		switch b {
		case 1, 2:
			msg, _ := br.ReadString('\n')
			scpErr = strings.TrimSpace(msg)
		case 'T':
			_, _ = br.ReadString('\n')
			_, _ = stdin.Write([]byte{0})
		case 'D':
			line, _ := br.ReadString('\n')
			if fields := strings.Fields(strings.TrimSpace(line)); len(fields) >= 3 {
				dirStack = append(dirStack, fields[2])
			}
			_, _ = stdin.Write([]byte{0})
		case 'E':
			_, _ = br.ReadString('\n')
			if len(dirStack) > 0 {
				dirStack = dirStack[:len(dirStack)-1]
			}
			_, _ = stdin.Write([]byte{0})
		case 'C':
			line, _ := br.ReadString('\n')
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) < 3 {
				t.Fatalf("bad C record: %q", line)
			}
			size, err := strconv.Atoi(fields[1])
			if err != nil {
				t.Fatalf("bad size in C record %q: %v", line, err)
			}
			_, _ = stdin.Write([]byte{0})
			body := make([]byte, size)
			if _, err := io.ReadFull(br, body); err != nil {
				t.Fatalf("read file body: %v", err)
			}
			if nul, err := br.ReadByte(); err != nil || nul != 0 {
				t.Fatalf("expected trailing NUL, got %d, %v", nul, err)
			}
			_, _ = stdin.Write([]byte{0})
			fullPath := fields[2]
			if len(dirStack) > 0 {
				fullPath = strings.Join(append(append([]string{}, dirStack...), fields[2]), "/")
			}
			files[fullPath] = string(body)
		}
	}
	_ = stdin.Close()
	if waitErr := sess.Wait(); waitErr != nil {
		var ee *gossh.ExitError
		if errors.As(waitErr, &ee) {
			code = ee.ExitStatus()
		} else {
			code = -1
		}
	}
	return files, scpErr, errBuf.String(), code
}

func TestSkillsLegacySCP(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	want := skill.Markdown(f.room, "")
	c := dialSSHAs(t, f.addr, "skills", f.device)

	for _, tc := range []struct {
		name       string
		signer     gossh.Signer
		cmd        string
		wantCode   int
		wantFile   string
		wantSCPErr string
		wantStderr string
	}{
		{"recursive_tunn", nil, "scp -r -f tunn", 0, "tunn/SKILL.md", "", ""},
		{"recursive_preserve_dashdash", nil, "scp -p -r -f -- tunn", 0, "tunn/SKILL.md", "", ""},
		{"single_file", nil, "scp -f tunn/SKILL.md", 0, "SKILL.md", "", ""},
		{"recursive_dot", nil, "scp -r -f .", 0, "./tunn/SKILL.md", "", ""},
		{"dir_without_r_rejected", nil, "scp -f tunn", 1, "", "not a regular file", ""},
		{"sink_mode_rejected", nil, "scp -t tunn", 1, "", "read-only", ""},
		{"missing_path_rejected", nil, "scp -f does-not-exist", 1, "", "No such file", ""},
		{"node_key_allowed", f.node, "scp -r -f tunn", 0, "tunn/SKILL.md", "", ""},
		{"paired_app_allowed", f.app, "scp -r -f tunn", 0, "tunn/SKILL.md", "", ""},
		{"stranger_refused", f.stranger, "scp -r -f tunn", 1, "", "", "not in a room"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := c
			if tc.signer != nil {
				cl = dialSSHAs(t, f.addr, "skills", tc.signer)
			}
			files, scpErr, stderr, code := runLegacySCP(t, cl, tc.cmd)
			if code != tc.wantCode {
				t.Fatalf("code=%d scpErr=%q stderr=%q, want code %d", code, scpErr, stderr, tc.wantCode)
			}
			if tc.wantFile != "" && (scpErr != "" || stderr != "" || files[tc.wantFile] != want) {
				t.Fatalf("file %q mismatch: scpErr=%q stderr=%q len=%d", tc.wantFile, scpErr, stderr, len(files[tc.wantFile]))
			}
			if tc.wantSCPErr != "" && !strings.Contains(scpErr, tc.wantSCPErr) {
				t.Errorf("scpErr=%q, want %q", scpErr, tc.wantSCPErr)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("stderr=%q, want %q", stderr, tc.wantStderr)
			}
		})
	}
}

func TestSkillsSessionUsageAndRemovedSubcommand(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	f.s.Public = ParsePublic("example.com:2222")
	wantSCP := "mkdir -p ~/.agents/skills && scp -P 2222 -r skills@example.com:tunn ~/.agents/skills/"

	c := dialSSHAs(t, f.addr, "skills", f.device)
	for _, cmd := range []string{"", "help", "--help", "-h"} {
		assertContainsAll(t, "skills@ "+cmd, mustRunSSH(t, c, cmd), "tunn", wantSCP)
	}
	if out, stderr, code := runSSH(t, c, "bogus"); code != 2 || out != "" || !strings.Contains(stderr, `unknown command "bogus"`) || !strings.Contains(stderr, wantSCP) {
		t.Errorf("skills@ bogus = (%d, %q, %q)", code, out, stderr)
	}
	assertContainsAll(t, "app skills@", mustRunSSH(t, dialSSHAs(t, f.addr, "skills", f.app), ""), "tunn", wantSCP)
	if _, stderr, code := runSSH(t, dialSSHAs(t, f.addr, "skills", f.stranger), ""); code != 1 || !strings.Contains(stderr, "not in a room") {
		t.Errorf("stranger skills@ = (%d, %q)", code, stderr)
	}

	// `skill` subcommand removed; help omits skills@ usage but mentions agent skill.
	ac := dialSSHAs(t, f.addr, "alice", f.device)
	if out, stderr, code := runSSH(t, ac, "skill"); code != 2 || out != "" || !strings.Contains(stderr, `unknown command "skill"`) || strings.Contains(stderr, "skills@") {
		t.Fatalf("ssh tunn.sh skill = (%d, %q, %q)", code, out, stderr)
	}
	helpOut := mustRunSSH(t, ac, "help")
	if strings.Contains(helpOut, "skills@") || !strings.Contains(helpOut, "agent skill") {
		t.Errorf("help unexpected:\n%s", helpOut)
	}
}

func TestSCPReadAckBounded(t *testing.T) {
	t.Parallel()
	payload := "\x01" + strings.Repeat("x", 16*1024)
	err := scpReadAck(bufio.NewReaderSize(strings.NewReader(payload), 64))
	if err == nil || !strings.Contains(err.Error(), "scp client error") || len(err.Error()) > 128 {
		t.Fatalf("scpReadAck() = %v (len=%d), want bounded scp client error", err, len(err.Error()))
	}
}

// Regression test for GHSA-2cq8-f6vp-3rjq (pkg/sftp < v1.13.13):
// RequestServer previously registered handles in openRequests before
// Request.open/opendir initialized Request.Method and reader/lister state.
// Pipelining SSH_FXP_OPEN+SSH_FXP_READ or SSH_FXP_OPENDIR+SSH_FXP_READDIR
// against the predicted sequential handle triggered a data race and panic
// in the edge process.
func TestSkillsSFTPPipelinedOpenReadRace(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	want := skill.Markdown(f.room, "")

	client := dialSSHAs(t, f.addr, "skills", f.device)
	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := sess.RequestSubsystem("sftp"); err != nil {
		t.Fatalf("RequestSubsystem(sftp): %v", err)
	}

	const (
		fxpInit    byte = 1
		fxpVersion byte = 2
		fxpOpen    byte = 3
		fxpClose   byte = 4
		fxpRead    byte = 5
		fxpOpendir byte = 11
		fxpReaddir byte = 12
		fxpStatus  byte = 101
		fxpHandle  byte = 102
		fxpData    byte = 103
		fxpName    byte = 104

		fxfRead uint32 = 0x00000001
	)

	frame := func(typ byte, body []byte) []byte {
		pkt := make([]byte, 0, 5+len(body))
		pkt = binary.BigEndian.AppendUint32(pkt, uint32(1+len(body)))
		pkt = append(pkt, typ)
		pkt = append(pkt, body...)
		return pkt
	}
	appendStr := func(b []byte, s string) []byte {
		b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
		return append(b, s...)
	}
	readPkt := func(r io.Reader) (byte, []byte, error) {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 0, nil, err
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n < 1 || n > 1<<20 {
			return 0, nil, fmt.Errorf("invalid sftp packet length %d", n)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return 0, nil, err
		}
		return buf[0], buf[1:], nil
	}
	parseHandle := func(payload []byte) (string, error) {
		if len(payload) < 8 {
			return "", fmt.Errorf("short handle payload: %d", len(payload))
		}
		hlen := binary.BigEndian.Uint32(payload[4:8])
		if len(payload) < 8+int(hlen) {
			return "", fmt.Errorf("truncated handle payload: %d < %d", len(payload), 8+hlen)
		}
		return string(payload[8 : 8+hlen]), nil
	}

	// Handshake: SSH_FXP_INIT -> SSH_FXP_VERSION.
	initBody := binary.BigEndian.AppendUint32(nil, 3)
	if _, err := stdin.Write(frame(fxpInit, initBody)); err != nil {
		t.Fatalf("write INIT: %v", err)
	}
	typ, _, err := readPkt(stdout)
	if err != nil || typ != fxpVersion {
		t.Fatalf("read VERSION = (%d, %v), want %d", typ, err, fxpVersion)
	}

	const (
		rounds         = 32
		pipelinedReads = 4
	)
	var reqID uint32 = 1
	nextID := func() uint32 {
		id := reqID
		reqID++
		return id
	}
	handleSeq := 0

	// Phase 1: pipelined SSH_FXP_OPEN + SSH_FXP_READ against predicted handle.
	for range rounds {
		handleSeq++
		predicted := strconv.Itoa(handleSeq)
		openID := nextID()

		var burst bytes.Buffer
		openBody := binary.BigEndian.AppendUint32(nil, openID)
		openBody = appendStr(openBody, "/tunn/SKILL.md")
		openBody = binary.BigEndian.AppendUint32(openBody, fxfRead)
		openBody = binary.BigEndian.AppendUint32(openBody, 0) // empty attrs
		burst.Write(frame(fxpOpen, openBody))

		readIDs := make(map[uint32]bool, pipelinedReads)
		for range pipelinedReads {
			rid := nextID()
			readIDs[rid] = true
			rb := binary.BigEndian.AppendUint32(nil, rid)
			rb = appendStr(rb, predicted)
			rb = binary.BigEndian.AppendUint64(rb, 0)
			rb = binary.BigEndian.AppendUint32(rb, 64)
			burst.Write(frame(fxpRead, rb))
		}

		if _, err := stdin.Write(burst.Bytes()); err != nil {
			t.Fatalf("write OPEN+READ burst (round %d): %v", handleSeq, err)
		}

		var actualHandle string
		for range 1 + pipelinedReads {
			rt, payload, err := readPkt(stdout)
			if err != nil {
				t.Fatalf("read OPEN+READ reply (round %d): %v", handleSeq, err)
			}
			if len(payload) < 4 {
				t.Fatalf("short reply payload: type=%d len=%d", rt, len(payload))
			}
			id := binary.BigEndian.Uint32(payload[:4])
			switch {
			case id == openID:
				if rt != fxpHandle {
					t.Fatalf("OPEN reply type = %d, want HANDLE (%d)", rt, fxpHandle)
				}
				actualHandle, err = parseHandle(payload)
				if err != nil {
					t.Fatalf("parseHandle: %v", err)
				}
			case readIDs[id]:
				if rt != fxpData && rt != fxpStatus {
					t.Fatalf("pipelined READ reply type = %d, want DATA or STATUS", rt)
				}
				if rt == fxpData && len(payload) >= 8 {
					dlen := binary.BigEndian.Uint32(payload[4:8])
					if len(payload) < 8+int(dlen) {
						t.Fatalf("truncated DATA payload: %d < %d", len(payload), 8+dlen)
					}
					got := string(payload[8 : 8+dlen])
					if !strings.HasPrefix(want, got) {
						t.Fatalf("pipelined READ data %q is not prefix of SKILL.md", got)
					}
				}
			default:
				t.Fatalf("unexpected reply id %d (type %d)", id, rt)
			}
		}

		closeID := nextID()
		cb := binary.BigEndian.AppendUint32(nil, closeID)
		cb = appendStr(cb, actualHandle)
		if _, err := stdin.Write(frame(fxpClose, cb)); err != nil {
			t.Fatalf("write CLOSE: %v", err)
		}
		rt, _, err := readPkt(stdout)
		if err != nil || rt != fxpStatus {
			t.Fatalf("CLOSE reply = (%d, %v), want STATUS", rt, err)
		}
	}

	// Phase 2: pipelined SSH_FXP_OPENDIR + SSH_FXP_READDIR against predicted handle.
	for range rounds {
		handleSeq++
		predicted := strconv.Itoa(handleSeq)
		openID := nextID()

		var burst bytes.Buffer
		openBody := binary.BigEndian.AppendUint32(nil, openID)
		openBody = appendStr(openBody, "/tunn")
		burst.Write(frame(fxpOpendir, openBody))

		readIDs := make(map[uint32]bool, pipelinedReads)
		for range pipelinedReads {
			rid := nextID()
			readIDs[rid] = true
			rb := binary.BigEndian.AppendUint32(nil, rid)
			rb = appendStr(rb, predicted)
			burst.Write(frame(fxpReaddir, rb))
		}

		if _, err := stdin.Write(burst.Bytes()); err != nil {
			t.Fatalf("write OPENDIR+READDIR burst (round %d): %v", handleSeq, err)
		}

		var actualHandle string
		for range 1 + pipelinedReads {
			rt, payload, err := readPkt(stdout)
			if err != nil {
				t.Fatalf("read OPENDIR+READDIR reply (round %d): %v", handleSeq, err)
			}
			if len(payload) < 4 {
				t.Fatalf("short reply payload: type=%d len=%d", rt, len(payload))
			}
			id := binary.BigEndian.Uint32(payload[:4])
			switch {
			case id == openID:
				if rt != fxpHandle {
					t.Fatalf("OPENDIR reply type = %d, want HANDLE (%d)", rt, fxpHandle)
				}
				actualHandle, err = parseHandle(payload)
				if err != nil {
					t.Fatalf("parseHandle: %v", err)
				}
			case readIDs[id]:
				if rt != fxpName && rt != fxpStatus {
					t.Fatalf("pipelined READDIR reply type = %d, want NAME or STATUS", rt)
				}
			default:
				t.Fatalf("unexpected reply id %d (type %d)", id, rt)
			}
		}

		closeID := nextID()
		cb := binary.BigEndian.AppendUint32(nil, closeID)
		cb = appendStr(cb, actualHandle)
		if _, err := stdin.Write(frame(fxpClose, cb)); err != nil {
			t.Fatalf("write CLOSE: %v", err)
		}
		rt, _, err := readPkt(stdout)
		if err != nil || rt != fxpStatus {
			t.Fatalf("CLOSE reply = (%d, %v), want STATUS", rt, err)
		}
	}

	if err := stdin.Close(); err != nil {
		t.Fatalf("stdin.Close: %v", err)
	}
	if _, err := io.Copy(io.Discard, stdout); err != nil {
		t.Fatalf("drain sftp stdout: %v", err)
	}
	_ = sess.Close()

	// Confirm the edge server remains healthy for subsequent SFTP clients.
	sc, err := sftp.NewClient(dialSSHAs(t, f.addr, "skills", f.device))
	if err != nil {
		t.Fatalf("post-burst sftp.NewClient: %v", err)
	}
	defer sc.Close()
	rf, err := sc.Open("/tunn/SKILL.md")
	if err != nil {
		t.Fatalf("post-burst Open: %v", err)
	}
	got, err := io.ReadAll(rf)
	_ = rf.Close()
	if err != nil || string(got) != want {
		t.Fatalf("post-burst SKILL.md mismatch: err=%v len=%d", err, len(got))
	}
}
