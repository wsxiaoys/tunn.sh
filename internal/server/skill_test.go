package server

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"charm.land/ssh"
	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

// keyedSession is an ssh.Session that captures stdout and stderr and reports
// one public key. The remaining methods are promoted from the embedded (nil)
// interface and never called.
type keyedSession struct {
	ssh.Session
	pk  ssh.PublicKey
	out bytes.Buffer
	err bytes.Buffer
}

func (f *keyedSession) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *keyedSession) Stderr() io.ReadWriter       { return &f.err }
func (f *keyedSession) PublicKey() ssh.PublicKey    { return f.pk }
func (f *keyedSession) Context() ssh.Context        { return nil }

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

	room, err := s.Mesh.Store.CreateRoom(deviceKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddDevice(room.ID, appKey, "app-ios", store.KindApp); err != nil {
		t.Fatal(err)
	}
	return &skillsTestFixture{
		s:        s,
		addr:     addr,
		room:     room.ID,
		device:   device,
		node:     node,
		app:      app,
		stranger: stranger,
	}
}

func TestSkillsSFTP(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	want := skill.Markdown(f.room)

	// Device, node, and paired app keys can all browse and read via SFTP as skills@.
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
			c := dialSSHAs(t, f.addr, "skills", tc.signer)
			sc, err := sftp.NewClient(c)
			if err != nil {
				t.Fatalf("sftp.NewClient: %v", err)
			}
			defer sc.Close()

			// List / and /tunn.
			rootEntries, err := sc.ReadDir("/")
			if err != nil {
				t.Fatalf("ReadDir(/): %v", err)
			}
			if len(rootEntries) != 1 || rootEntries[0].Name() != "tunn" || !rootEntries[0].IsDir() {
				t.Fatalf("ReadDir(/) = %+v, want [tunn/]", rootEntries)
			}
			for _, dir := range []string{"/tunn", "tunn"} {
				entries, err := sc.ReadDir(dir)
				if err != nil {
					t.Fatalf("ReadDir(%q): %v", dir, err)
				}
				if len(entries) != 1 || entries[0].Name() != "SKILL.md" || entries[0].IsDir() || entries[0].Size() != int64(len(want)) {
					t.Fatalf("ReadDir(%q) = %+v, want [SKILL.md (%d bytes)]", dir, entries, len(want))
				}
			}

			// Stat both relative and absolute paths.
			for _, p := range []string{"/", ".", "/tunn", "tunn"} {
				fi, err := sc.Stat(p)
				if err != nil || !fi.IsDir() {
					t.Errorf("Stat(%q) = %v, %v; want dir", p, fi, err)
				}
			}
			for _, p := range []string{"/tunn/SKILL.md", "tunn/SKILL.md"} {
				fi, err := sc.Stat(p)
				if err != nil || fi.IsDir() || fi.Size() != int64(len(want)) {
					t.Errorf("Stat(%q) = %v, %v; want file of %d bytes", p, fi, err, len(want))
				}
				rf, err := sc.Open(p)
				if err != nil {
					t.Fatalf("Open(%q): %v", p, err)
				}
				b, err := io.ReadAll(rf)
				_ = rf.Close()
				if err != nil {
					t.Fatalf("ReadAll(%q): %v", p, err)
				}
				if string(b) != want {
					t.Errorf("Open(%q) content mismatch", p)
				}
			}

			// Non-existent path returns os.ErrNotExist.
			if _, err := sc.Stat("tunn/nope.md"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Stat(missing) = %v, want os.ErrNotExist", err)
			}
			if _, err := sc.Open("nope"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Open(missing) = %v, want os.ErrNotExist", err)
			}

			// Read-only enforcement: all mutating operations are rejected.
			if _, err := sc.Create("tunn/evil.md"); !os.IsPermission(err) {
				t.Errorf("Create new file = %v, want permission denied", err)
			}
			if _, err := sc.Create("tunn/SKILL.md"); !os.IsPermission(err) {
				t.Errorf("Create overwrite = %v, want permission denied", err)
			}
			if err := sc.Mkdir("other"); !os.IsPermission(err) {
				t.Errorf("Mkdir = %v, want permission denied", err)
			}
			if err := sc.Remove("tunn/SKILL.md"); !os.IsPermission(err) {
				t.Errorf("Remove = %v, want permission denied", err)
			}
			if err := sc.RemoveDirectory("tunn"); !os.IsPermission(err) {
				t.Errorf("RemoveDirectory = %v, want permission denied", err)
			}
			if err := sc.Rename("tunn/SKILL.md", "tunn/other.md"); !os.IsPermission(err) {
				t.Errorf("Rename = %v, want permission denied", err)
			}
			if err := sc.Chmod("tunn/SKILL.md", 0o777); !os.IsPermission(err) {
				t.Errorf("Chmod = %v, want permission denied", err)
			}
		})
	}

	// Refusal cases for SFTP subsystem.
	for _, tc := range []struct {
		name       string
		user       string
		signer     gossh.Signer
		wantStderr string
	}{
		{"unknown_key", "skills", f.stranger, "not in a room"},
		{"wrong_user", "alice", f.device, "sftp is only available for skills@"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := dialSSHAs(t, f.addr, tc.user, tc.signer)
			sess, err := c.NewSession()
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
			err = sess.Wait()
			if err == nil {
				t.Fatalf("expected sftp refusal for %s, got exit 0", tc.name)
			}
			if !strings.Contains(string(stderrBytes), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", string(stderrBytes), tc.wantStderr)
			}
		})
	}
}

// runLegacySCP runs a legacy SCP command against c, driving the client side
// of the SCP source protocol and returning all received files (path -> body),
// any SCP error message, stderr, and the exit code.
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

	// Send initial ack for source mode (-f).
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
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) >= 3 {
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
			name := fields[2]
			_, _ = stdin.Write([]byte{0})
			body := make([]byte, size)
			if _, err := io.ReadFull(br, body); err != nil {
				t.Fatalf("read file body: %v", err)
			}
			if nul, err := br.ReadByte(); err != nil || nul != 0 {
				t.Fatalf("expected trailing NUL, got %d, %v", nul, err)
			}
			_, _ = stdin.Write([]byte{0})
			fullPath := name
			if len(dirStack) > 0 {
				fullPath = strings.Join(append(append([]string{}, dirStack...), name), "/")
			}
			files[fullPath] = string(body)
		}
	}
	_ = stdin.Close()
	waitErr := sess.Wait()
	if waitErr != nil {
		if ee, ok := waitErr.(*gossh.ExitError); ok {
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
	want := skill.Markdown(f.room)

	c := dialSSHAs(t, f.addr, "skills", f.device)

	t.Run("recursive_tunn", func(t *testing.T) {
		files, scpErr, stderr, code := runLegacySCP(t, c, "scp -r -f tunn")
		if code != 0 || scpErr != "" || stderr != "" {
			t.Fatalf("code=%d scpErr=%q stderr=%q", code, scpErr, stderr)
		}
		if got := files["tunn/SKILL.md"]; got != want {
			t.Errorf("tunn/SKILL.md mismatch (got %d bytes, want %d)", len(got), len(want))
		}
	})

	t.Run("recursive_preserve_dashdash", func(t *testing.T) {
		files, scpErr, stderr, code := runLegacySCP(t, c, "scp -p -r -f -- tunn")
		if code != 0 || scpErr != "" || stderr != "" {
			t.Fatalf("code=%d scpErr=%q stderr=%q", code, scpErr, stderr)
		}
		if got := files["tunn/SKILL.md"]; got != want {
			t.Errorf("tunn/SKILL.md mismatch")
		}
	})

	t.Run("single_file", func(t *testing.T) {
		files, scpErr, stderr, code := runLegacySCP(t, c, "scp -f tunn/SKILL.md")
		if code != 0 || scpErr != "" || stderr != "" {
			t.Fatalf("code=%d scpErr=%q stderr=%q", code, scpErr, stderr)
		}
		if got := files["SKILL.md"]; got != want {
			t.Errorf("SKILL.md mismatch")
		}
	})

	t.Run("recursive_dot", func(t *testing.T) {
		files, scpErr, stderr, code := runLegacySCP(t, c, "scp -r -f .")
		if code != 0 || scpErr != "" || stderr != "" {
			t.Fatalf("code=%d scpErr=%q stderr=%q", code, scpErr, stderr)
		}
		if got := files["./tunn/SKILL.md"]; got != want {
			t.Errorf("./tunn/SKILL.md mismatch; got keys %v", files)
		}
	})

	t.Run("dir_without_r_rejected", func(t *testing.T) {
		_, scpErr, _, code := runLegacySCP(t, c, "scp -f tunn")
		if code != 1 || !strings.Contains(scpErr, "not a regular file") {
			t.Errorf("code=%d scpErr=%q, want exit 1 + not a regular file", code, scpErr)
		}
	})

	t.Run("sink_mode_rejected", func(t *testing.T) {
		_, scpErr, _, code := runLegacySCP(t, c, "scp -t tunn")
		if code != 1 || !strings.Contains(scpErr, "read-only") {
			t.Errorf("code=%d scpErr=%q, want exit 1 + read-only", code, scpErr)
		}
	})

	t.Run("missing_path_rejected", func(t *testing.T) {
		_, scpErr, _, code := runLegacySCP(t, c, "scp -f does-not-exist")
		if code != 1 || !strings.Contains(scpErr, "No such file") {
			t.Errorf("code=%d scpErr=%q, want exit 1 + No such file", code, scpErr)
		}
	})

	t.Run("node_key_allowed", func(t *testing.T) {
		nc := dialSSHAs(t, f.addr, "skills", f.node)
		files, scpErr, stderr, code := runLegacySCP(t, nc, "scp -r -f tunn")
		if code != 0 || scpErr != "" || stderr != "" || files["tunn/SKILL.md"] != want {
			t.Fatalf("node scp: code=%d scpErr=%q stderr=%q", code, scpErr, stderr)
		}
	})

	t.Run("stranger_refused", func(t *testing.T) {
		sc := dialSSHAs(t, f.addr, "skills", f.stranger)
		_, _, stderr, code := runLegacySCP(t, sc, "scp -r -f tunn")
		if code != 1 || !strings.Contains(stderr, "not in a room") {
			t.Errorf("stranger scp: code=%d stderr=%q", code, stderr)
		}
	})

	t.Run("paired_app_allowed", func(t *testing.T) {
		ac := dialSSHAs(t, f.addr, "skills", f.app)
		files, scpErr, stderr, code := runLegacySCP(t, ac, "scp -r -f tunn")
		if code != 0 || scpErr != "" || stderr != "" || files["tunn/SKILL.md"] != want {
			t.Fatalf("app scp: code=%d scpErr=%q stderr=%q", code, scpErr, stderr)
		}
	})
}

func TestSkillsSessionUsage(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	f.s.Public = ParsePublic("example.com:2222")
	wantSCP := "mkdir -p ~/.agents/skills && scp -P 2222 -r skills@example.com:tunn ~/.agents/skills/"

	c := dialSSHAs(t, f.addr, "skills", f.device)

	for _, cmd := range []string{"", "help", "--help", "-h"} {
		out, stderr, code := runSSH(t, c, cmd)
		if code != 0 || stderr != "" {
			t.Errorf("skills@ %q: code=%d stderr=%q", cmd, code, stderr)
		}
		if !strings.Contains(out, "tunn") || !strings.Contains(out, wantSCP) {
			t.Errorf("skills@ %q output missing skill/scp:\n%s", cmd, out)
		}
	}

	out, stderr, code := runSSH(t, c, "bogus")
	if code != 2 || out != "" || !strings.Contains(stderr, `unknown command "bogus"`) || !strings.Contains(stderr, wantSCP) {
		t.Errorf("skills@ bogus: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// Paired app receives usage output on empty args.
	ac := dialSSHAs(t, f.addr, "skills", f.app)
	if out, stderr, code := runSSH(t, ac, ""); code != 0 || stderr != "" || !strings.Contains(out, "tunn") || !strings.Contains(out, wantSCP) {
		t.Errorf("app skills@: code=%d stderr=%q out=%q", code, stderr, out)
	}

	// Stranger is refused even with empty args.
	sc := dialSSHAs(t, f.addr, "skills", f.stranger)
	if _, stderr, code := runSSH(t, sc, ""); code != 1 || !strings.Contains(stderr, "not in a room") {
		t.Errorf("stranger skills@: code=%d stderr=%q", code, stderr)
	}
}

func TestSkillSubcommandRemoved(t *testing.T) {
	t.Parallel()
	f := newSkillsTestFixture(t)
	c := dialSSHAs(t, f.addr, "alice", f.device)
	out, stderr, code := runSSH(t, c, "skill")
	if code != 2 || out != "" {
		t.Fatalf("ssh tunn.sh skill: code=%d out=%q stderr=%q; want exit 2", code, out, stderr)
	}
	if !strings.Contains(stderr, `unknown command "skill"`) {
		t.Errorf("stderr missing unknown command: %q", stderr)
	}
	if strings.Contains(stderr, "skills@") {
		t.Errorf("help stderr should omit skills@ usage:\n%s", stderr)
	}

	helpOut, helpErr, helpCode := runSSH(t, c, "help")
	if helpCode != 0 || helpErr != "" {
		t.Fatalf("ssh tunn.sh help: code=%d out=%q stderr=%q; want exit 0", helpCode, helpOut, helpErr)
	}
	if strings.Contains(helpOut, "skills@") {
		t.Errorf("help should omit skills@ usage:\n%s", helpOut)
	}
	if !strings.Contains(helpOut, "agent skill") {
		t.Errorf("help should still mention agent skill under install/connect:\n%s", helpOut)
	}
}

func TestCmdInstallPS1(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh:2222"), clients: newClientSet()}

	dialSess := &keyedSession{}
	if code := s.cmdInstall(dialSess, []string{"--ps1"}); code != 0 {
		t.Fatalf("cmdInstall --ps1 = %d, want 0 (stderr %q)", code, dialSess.err.String())
	}
	if got := dialSess.out.String(); !strings.Contains(got, "& $bin install --relay 'tunn.sh:2222'") {
		t.Errorf("cmdInstall --ps1 unexpected:\n%s", got)
	}

	jumpSess := &keyedSession{}
	if code := s.cmdInstall(jumpSess, []string{"--ps1", "--dial=false"}); code != 0 {
		t.Fatalf("cmdInstall --ps1 --dial=false = %d, want 0 (stderr %q)", code, jumpSess.err.String())
	}
	if got, want := jumpSess.out.String(), sshconfig.SnippetPS1("tunn.sh", "2222", ""); got != want {
		t.Errorf("cmdInstall --ps1 --dial=false mismatch:\n%s\nwant:\n%s", got, want)
	}

	badSess := &keyedSession{}
	if code := s.cmdInstall(badSess, []string{"--nope"}); code != 2 {
		t.Fatalf("cmdInstall --nope = %d, want 2", code)
	}
	if !strings.Contains(badSess.err.String(), "usage: install [--dial=false] [--ps1]") {
		t.Errorf("cmdInstall --nope stderr = %q", badSess.err.String())
	}
}

func TestSCPReadAckBounded(t *testing.T) {
	t.Parallel()
	// Unterminated client error frame larger than bufio.Reader's buffer must
	// not read unbounded input.
	payload := "\x01" + strings.Repeat("x", 16*1024)
	r := bufio.NewReaderSize(strings.NewReader(payload), 64)
	err := scpReadAck(r)
	if err == nil || !strings.Contains(err.Error(), "scp client error") {
		t.Fatalf("scpReadAck() = %v, want scp client error", err)
	}
	if len(err.Error()) > 128 {
		t.Errorf("scpReadAck error length = %d, want bounded to buffer size", len(err.Error()))
	}
}
