package node

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func TestNormalizeWindowsSFTPPath(t *testing.T) {
	t.Parallel()
	const home = `C:\Users\Alice`

	allowed := []struct {
		name string
		home string
		raw  string
		want string
	}{
		// Relative paths resolve against home.
		{name: "empty", home: home, raw: "", want: "/C:/Users/Alice"},
		{name: "dot", home: home, raw: ".", want: "/C:/Users/Alice"},
		{name: "relative_file", home: home, raw: "notes.txt", want: "/C:/Users/Alice/notes.txt"},
		{name: "relative_slash", home: home, raw: "sub/dir/file.txt", want: "/C:/Users/Alice/sub/dir/file.txt"},
		{name: "relative_backslash", home: home, raw: `sub\dir\file.txt`, want: "/C:/Users/Alice/sub/dir/file.txt"},
		{name: "relative_parent", home: home, raw: `..\Bob\file.txt`, want: "/C:/Users/Bob/file.txt"},
		{name: "relative_parent_clamps_to_home_drive_root", home: home, raw: `../../../../escape.txt`, want: "/C:/escape.txt"},
		{name: "relative_home_on_secondary_drive", home: `D:\Work\Repo`, raw: `src\main.go`, want: "/D:/Work/Repo/src/main.go"},
		{name: "relative_home_at_drive_root", home: `C:\`, raw: `foo.txt`, want: "/C:/foo.txt"},

		// Absolute Windows drive paths in all spellings.
		{name: "drive_forward_slash", home: home, raw: "C:/Temp/file.txt", want: "/C:/Temp/file.txt"},
		{name: "drive_backslash", home: home, raw: `C:\Temp\file.txt`, want: "/C:/Temp/file.txt"},
		{name: "drive_leading_slash", home: home, raw: "/C:/Temp/file.txt", want: "/C:/Temp/file.txt"},
		{name: "drive_leading_slash_backslashes", home: home, raw: `/C:\Temp\file.txt`, want: "/C:/Temp/file.txt"},
		{name: "drive_lowercase_canonicalized", home: home, raw: `c:/temp/file.txt`, want: "/C:/temp/file.txt"},
		{name: "drive_root_slash", home: home, raw: "C:/", want: "/C:/"},
		{name: "drive_root_backslash", home: home, raw: `C:\`, want: "/C:/"},
		{name: "drive_root_bare", home: home, raw: "C:", want: "/C:/"},
		{name: "drive_root_leading_slash_bare", home: home, raw: "/C:", want: "/C:/"},
		{name: "drive_root_leading_slash", home: home, raw: "/C:/", want: "/C:/"},
		{name: "drive_dotdot_clamps_at_root", home: home, raw: `C:\Temp\..\..\Windows`, want: "/C:/Windows"},

		// Secondary drive syntax.
		{name: "secondary_drive_forward", home: home, raw: "D:/data/archive.tar", want: "/D:/data/archive.tar"},
		{name: "secondary_drive_backslash", home: home, raw: `D:\data\archive.tar`, want: "/D:/data/archive.tar"},
		{name: "secondary_drive_leading_slash", home: home, raw: "/D:/data/archive.tar", want: "/D:/data/archive.tar"},
		{name: "secondary_drive_bare", home: home, raw: "E:", want: "/E:/"},

		// Single-leading-slash root-relative paths resolve against home's drive
		// letter when home is a Windows drive path (fallback to single-slash
		// when home has no drive).
		{name: "single_root", home: home, raw: "/", want: "/C:/"},
		{name: "single_slash_path", home: home, raw: "/Windows/Temp", want: "/C:/Windows/Temp"},
		{name: "single_backslash_path", home: home, raw: `\Windows\Temp`, want: "/C:/Windows/Temp"},
		{name: "single_root_secondary_home", home: `D:\Work`, raw: "/", want: "/D:/"},
		{name: "single_slash_secondary_home", home: `D:\Work`, raw: "/Data/file.txt", want: "/D:/Data/file.txt"},
		{name: "single_dotfile_at_root", home: home, raw: "/.gitignore", want: "/C:/.gitignore"},
		{name: "single_root_no_drive_home", home: "", raw: "/", want: "/"},
		{name: "single_slash_no_drive_home", home: "", raw: "/Windows/Temp", want: "/Windows/Temp"},

		// Non-reserved names similar to DOS devices must remain allowed.
		{name: "non_reserved_null", home: home, raw: "NULL", want: "/C:/Users/Alice/NULL"},
		{name: "non_reserved_console", home: home, raw: "CONSOLE.txt", want: "/C:/Users/Alice/CONSOLE.txt"},
		{name: "non_reserved_com10", home: home, raw: "COM10", want: "/C:/Users/Alice/COM10"},
		{name: "non_reserved_lpt10", home: home, raw: "LPT10.log", want: "/C:/Users/Alice/LPT10.log"},
		{name: "non_reserved_ext_nul", home: home, raw: "file.nul", want: "/C:/Users/Alice/file.nul"},
		{name: "non_reserved_dot_nul", home: home, raw: ".nul", want: "/C:/Users/Alice/.nul"},
	}

	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			got, err := normalizeWindowsSFTPPath(tc.home, tc.raw)
			if err != nil {
				t.Fatalf("normalizeWindowsSFTPPath(%q, %q) unexpected error: %v", tc.home, tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("normalizeWindowsSFTPPath(%q, %q) = %q, want %q", tc.home, tc.raw, got, tc.want)
			}
		})
	}

	rejected := []struct {
		name string
		raw  string
	}{
		// UNC paths
		{name: "unc_backslash", raw: `\\server\share\file`},
		{name: "unc_backslash_root", raw: `\\server\share`},
		{name: "unc_forward_slash", raw: `//server/share/file`},
		{name: "unc_forward_root", raw: `//server/share`},
		{name: "unc_leading_slash_two_backslashes", raw: `/\\server\share\file`},
		{name: "unc_leading_slash_one_backslash", raw: `/\server\share\file`},
		{name: "unc_backslash_forward_slash", raw: `\/server/share/file`},
		{name: "unc_triple_slash", raw: `///server/share/file`},
		{name: "unc_triple_backslash", raw: `\\\server\share\file`},
		{name: "bare_double_backslash", raw: `\\`},
		{name: "bare_double_slash", raw: `//`},

		// Win32 & NT device namespace paths
		{name: "device_extended_backslash", raw: `\\?\C:\foo`},
		{name: "device_extended_unc", raw: `\\?\UNC\server\share\file`},
		{name: "device_dot_pipe", raw: `\\.\pipe\foo`},
		{name: "device_dot_nul", raw: `\\.\NUL`},
		{name: "device_forward_extended", raw: `//?/C:/foo`},
		{name: "device_forward_pipe", raw: `//./pipe/foo`},
		{name: "device_forward_nul", raw: `//./NUL`},
		{name: "device_mixed_slash_extended", raw: `/\?\C:\foo`},
		{name: "device_mixed_slash_dot", raw: `/\.\pipe\foo`},
		{name: "nt_object_namespace_backslash", raw: `\??\C:\foo`},
		{name: "nt_object_namespace_forward", raw: `/??/C:/foo`},
		{name: "nt_object_namespace_bare", raw: `/??`},

		// Traversal-obfuscated NT Object Manager / UNC / Named Pipe bypasses
		{name: "bypass_dot_nt_unc", raw: `/./??/UNC/127.0.0.1/c$/Windows/win.ini`},
		{name: "bypass_dotdot_nt_unc", raw: `/a/../??/UNC/127.0.0.1/share/file`},
		{name: "bypass_dot_nt_pipe", raw: `/./??/pipe/openssh-ssh-agent`},
		{name: "bypass_dotdot_nt_pipe", raw: `/a/../??/pipe/docker_engine`},
		{name: "bypass_dotdot_nt_globalroot", raw: `/a/../??/GLOBALROOT/Device/Null`},
		{name: "bypass_dot_nt_drive", raw: `/./??/C:/Windows/win.ini`},
		{name: "bypass_backslash_dot_nt_drive", raw: `\.\??\C:\Windows\win.ini`},
		{name: "bypass_dot_single_question", raw: `/./?/C:/Windows/win.ini`},
		{name: "bypass_dot_drive_injection", raw: `/./C:/Windows/win.ini`},
		{name: "bypass_dotdot_drive_injection", raw: `/a/../C:/Windows/win.ini`},
		{name: "question_mark_in_filename", raw: `C:/Temp/bad?name.txt`},

		// Win32 reserved DOS device names (bare, with extension, trailing space/dot, nested)
		{name: "dos_dev_nul", raw: `NUL`},
		{name: "dos_dev_nul_lower", raw: `nul`},
		{name: "dos_dev_nul_ext", raw: `NUL.txt`},
		{name: "dos_dev_nul_space_ext", raw: `NUL .txt`},
		{name: "dos_dev_nul_trailing_dot", raw: `NUL.`},
		{name: "dos_dev_nul_trailing_space", raw: `NUL `},
		{name: "dos_dev_con", raw: `C:/Temp/CON`},
		{name: "dos_dev_prn", raw: `sub/PRN.log`},
		{name: "dos_dev_aux", raw: `/AUX`},
		{name: "dos_dev_com1", raw: `C:\Temp\COM1`},
		{name: "dos_dev_com9_ext", raw: `C:/Temp/com9.bin`},
		{name: "dos_dev_lpt1", raw: `D:/LPT1`},
		{name: "dos_dev_lpt9_nested", raw: `C:/Temp/LPT9/file.txt`},
		{name: "dos_dev_conin", raw: `CONIN$`},
		{name: "dos_dev_conout", raw: `C:/Temp/conout$.txt`},

		// NTFS Alternate Data Streams (':' after drive letter)
		{name: "ads_relative", raw: `file.txt:ads`},
		{name: "ads_data_stream", raw: `file.txt::$DATA`},
		{name: "ads_drive_forward", raw: `C:/Temp/file.txt:stream`},
		{name: "ads_drive_leading_slash", raw: `/C:/Temp/file.txt:stream`},
		{name: "ads_root_relative", raw: `/Temp/file.txt:stream`},
		{name: "ads_parent_dir", raw: `C:/Temp/dir:ads/child.txt`},
		{name: "ads_traversal_obfuscated", raw: `C:/Temp/dir:ads/../child.txt`},

		// Ambiguous drive-relative paths & NUL byte
		{name: "drive_relative", raw: `C:foo.txt`},
		{name: "leading_slash_drive_relative", raw: `/C:foo.txt`},
		{name: "double_colon_drive", raw: `C::/foo.txt`},
		{name: "nul_byte", raw: "C:/Temp/foo\x00bar"},
	}

	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			got, err := normalizeWindowsSFTPPath(home, tc.raw)
			if err == nil {
				t.Fatalf("normalizeWindowsSFTPPath(%q, %q) = %q, nil; want error", home, tc.raw, got)
			}
		})
	}
}

func makeRawSFTPPacket(typ byte, body []byte) []byte {
	pkt := make([]byte, 5+len(body))
	binary.BigEndian.PutUint32(pkt[:4], uint32(1+len(body)))
	pkt[4] = typ
	copy(pkt[5:], body)
	return pkt
}

func readRawSFTPPacket(t *testing.T, r io.Reader) (byte, []byte) {
	t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read packet length: %v", err)
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 {
		t.Fatal("zero-length SFTP packet")
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		t.Fatalf("read packet payload: %v", err)
	}
	return payload[0], payload[1:]
}

type memRWC struct {
	r io.Reader
	w *bytes.Buffer
}

func (m *memRWC) Read(p []byte) (int, error)  { return m.r.Read(p) }
func (m *memRWC) Write(p []byte) (int, error) { return m.w.Write(p) }
func (m *memRWC) Close() error                { return nil }

func TestWinSFTPConnPacketRewriteAndReject(t *testing.T) {
	t.Parallel()
	const home = `C:\Users\Alice`

	var clientIn bytes.Buffer
	var clientOut bytes.Buffer

	// 1. Single-path packet (STAT) with Windows backslash drive path -> rewritten.
	var statBody []byte
	statBody = binary.BigEndian.AppendUint32(statBody, 11)
	statBody = appendSFTPString(statBody, `D:\work\hello.txt`)
	clientIn.Write(makeRawSFTPPacket(sftpFXPStat, statBody))

	// 2. Rejected UNC packet (OPEN) -> must NOT reach server; synthetic STATUS(3) written.
	var uncBody []byte
	uncBody = binary.BigEndian.AppendUint32(uncBody, 12)
	uncBody = appendSFTPString(uncBody, `\\evil\share\secret`)
	uncBody = binary.BigEndian.AppendUint32(uncBody, 1) // pflags
	clientIn.Write(makeRawSFTPPacket(sftpFXPOpen, uncBody))

	// 3. Dual-path packet (RENAME) with rejected 2nd path -> must NOT reach server.
	var badRename []byte
	badRename = binary.BigEndian.AppendUint32(badRename, 13)
	badRename = appendSFTPString(badRename, `C:\Users\Alice\ok.txt`)
	badRename = appendSFTPString(badRename, `//./NUL`)
	clientIn.Write(makeRawSFTPPacket(sftpFXPRename, badRename))

	// 4. Extended posix-rename@openssh.com with valid drive paths -> both rewritten.
	var extRename []byte
	extRename = binary.BigEndian.AppendUint32(extRename, 14)
	extRename = appendSFTPString(extRename, "posix-rename@openssh.com")
	extRename = appendSFTPString(extRename, `sub\old.txt`)
	extRename = appendSFTPString(extRename, `D:\new.txt`)
	clientIn.Write(makeRawSFTPPacket(sftpFXPExtended, extRename))

	// 5. Non-path WRITE packet streams straight through untouched.
	var writeBody []byte
	writeBody = binary.BigEndian.AppendUint32(writeBody, 15)
	writeBody = appendSFTPString(writeBody, "handle-1")
	writeBody = binary.BigEndian.AppendUint64(writeBody, 0)
	writeBody = appendSFTPString(writeBody, "bulk-payload-data")
	clientIn.Write(makeRawSFTPPacket(6, writeBody)) // SSH_FXP_WRITE = 6

	w := newWinSFTPConn(&memRWC{r: &clientIn, w: &clientOut}, home)

	// Simulate an in-progress two-call pkg/sftp sendPacket (header first, payload later)
	// before Read() encounters the rejected packets to verify zero packet interleaving.
	serverReplyBody := make([]byte, 8)
	binary.BigEndian.PutUint32(serverReplyBody[0:4], 11)
	binary.BigEndian.PutUint32(serverReplyBody[4:8], 0)
	fullServerReply := makeRawSFTPPacket(sftpFXPStatus, serverReplyBody)
	if _, err := w.Write(fullServerReply[:9]); err != nil {
		t.Fatalf("write header half: %v", err)
	}

	// Read 1: rewritten STAT packet.
	typ, body := readRawSFTPPacket(t, w)
	if typ != sftpFXPStat {
		t.Fatalf("pkt 1 type = %d, want %d", typ, sftpFXPStat)
	}
	gotPath, _, ok := decodeSFTPString(body[4:])
	if !ok || gotPath != "/D:/work/hello.txt" {
		t.Fatalf("pkt 1 path = %q (ok=%v), want /D:/work/hello.txt", gotPath, ok)
	}

	// Read 2: packets 12 and 13 must be skipped (rejected) and we receive packet 14 (extended posix-rename).
	typ, body = readRawSFTPPacket(t, w)
	if typ != sftpFXPExtended {
		t.Fatalf("pkt 2 type = %d, want %d (extended)", typ, sftpFXPExtended)
	}
	if gotID := binary.BigEndian.Uint32(body[:4]); gotID != 14 {
		t.Fatalf("pkt 2 id = %d, want 14", gotID)
	}
	extName, rest, ok := decodeSFTPString(body[4:])
	if !ok || extName != "posix-rename@openssh.com" {
		t.Fatalf("pkt 2 extName = %q (ok=%v)", extName, ok)
	}
	oldP, rest, ok := decodeSFTPString(rest)
	if !ok || oldP != "/C:/Users/Alice/sub/old.txt" {
		t.Fatalf("pkt 2 oldpath = %q, want /C:/Users/Alice/sub/old.txt", oldP)
	}
	newP, _, ok := decodeSFTPString(rest)
	if !ok || newP != "/D:/new.txt" {
		t.Fatalf("pkt 2 newpath = %q, want /D:/new.txt", newP)
	}

	// Finish the two-call server reply AFTER synthetic statuses were emitted.
	if _, err := w.Write(fullServerReply[9:]); err != nil {
		t.Fatalf("write payload half: %v", err)
	}

	// Read 3: WRITE packet passed through intact.
	typ, body = readRawSFTPPacket(t, w)
	if typ != 6 || !bytes.Equal(body, writeBody) {
		t.Fatalf("pkt 3 WRITE mismatch: type=%d len=%d", typ, len(body))
	}

	// Verify all three packets written to clientOut are cleanly framed with zero interleaving:
	// synthetic status for ID 12, synthetic status for ID 13, then completed server reply for ID 11.
	for _, want := range []struct {
		id   uint32
		code uint32
	}{
		{id: 12, code: sftpFXPermissionDenied},
		{id: 13, code: sftpFXPermissionDenied},
		{id: 11, code: 0},
	} {
		rt, rb := readRawSFTPPacket(t, &clientOut)
		if rt != sftpFXPStatus {
			t.Fatalf("clientOut type = %d, want STATUS (%d)", rt, sftpFXPStatus)
		}
		gotID := binary.BigEndian.Uint32(rb[0:4])
		gotCode := binary.BigEndian.Uint32(rb[4:8])
		if gotID != want.id || gotCode != want.code {
			t.Fatalf("clientOut status = (id=%d, code=%d), want (id=%d, code=%d)", gotID, gotCode, want.id, want.code)
		}
	}
	if clientOut.Len() != 0 {
		t.Fatalf("trailing bytes in clientOut: %d", clientOut.Len())
	}
}

func triggerProbe(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func siblingReadyWaitCommand() string {
	if runtime.GOOS == "windows" {
		return `Write-Output "SIBLING_READY"; $null = [Console]::In.ReadLine(); Write-Output "SIBLING_DONE"`
	}
	return "printf 'SIBLING_READY\\n'; read line; printf 'SIBLING_DONE\\n'"
}

func simpleEchoCommand(tag string) string {
	if runtime.GOOS == "windows" {
		return `Write-Output "` + tag + `"`
	}
	return "printf '" + tag + "\\n'"
}

func TestSFTPDisconnectClosesChannelReleasesFileAndKeepsSiblingAlive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Setenv("SHELL", "/bin/sh")
	}

	home := t.TempDir()
	srv, k := newAuthedServer(t, "")
	srv.sftpHome = home
	srv.sftpDisconnectGrace = 150 * time.Millisecond
	startNodeListener(t, srv)

	tr := newResumeTestTransport(srv)
	probeCh := make(chan struct{}, 1)
	cl := dialSSHOverResume(t, srv, tr, k, probeCh)

	// Start a sibling exec channel on the same resumable SSH connection so we
	// prove expiring the SFTP disconnect timer closes ONLY the SFTP channel.
	sibSess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("sibling NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sibSess.Close() })
	sibIn, err := sibSess.StdinPipe()
	if err != nil {
		t.Fatalf("sibling StdinPipe: %v", err)
	}
	var sibOut lockedBuf
	sibSess.Stdout = &sibOut
	sibSess.Stderr = &sibOut
	if err := sibSess.Start(siblingReadyWaitCommand()); err != nil {
		t.Fatalf("sibling Start: %v", err)
	}
	eventually(t, 15*time.Second, "sibling exec ready", func() bool {
		return strings.Contains(sibOut.String(), "SIBLING_READY")
	})

	// Open an SFTP upload and leave the file handle open mid-transfer.
	sc, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	// Close the underlying SSH client before sc.Close() so cleanup never blocks
	// waiting for an SFTP channel EOF while the resumable transport is offline.
	t.Cleanup(func() {
		_ = cl.Close()
		_ = sc.Close()
	})

	f, err := sc.Create("aborted-upload.bin")
	if err != nil {
		t.Fatalf("sftp Create: %v", err)
	}
	if _, err := f.Write([]byte("partial-upload-bytes")); err != nil {
		t.Fatalf("sftp Write: %v", err)
	}

	targetPath := filepath.Join(home, "aborted-upload.bin")
	if _, err := os.Stat(targetPath); err != nil {
		t.Fatalf("expected target file on host before disconnect: %v", err)
	}

	if got := srv.activeSFTP.Load(); got != 1 {
		t.Fatalf("activeSFTP before disconnect = %d, want 1", got)
	}

	// Cut the transport and keep it offline past sftpDisconnectGrace (far
	// shorter than the 15-minute SSH ResumeGraceTTL).
	tr.setOffline(true)
	tr.cut()

	// Wait for the server-side SFTP channel to exit after the short grace
	// window while the SSH transport is still offline.
	eventually(t, 5*time.Second, "SFTP channel closed by disconnect grace timer", func() bool {
		return srv.activeSFTP.Load() == 0
	})

	// With the SFTP server exited and file handle closed, deleting, recreating,
	// and atomically renaming onto the exact same filename must all succeed
	// immediately on the first try while the transport is still offline.
	if err := os.Remove(targetPath); err != nil {
		t.Fatalf("os.Remove after SFTP disconnect grace: %v", err)
	}
	if err := os.WriteFile(targetPath, []byte("recreated"), 0o644); err != nil {
		t.Fatalf("os.WriteFile recreate after SFTP disconnect grace: %v", err)
	}
	tmpPath := filepath.Join(home, "replacement.tmp")
	if err := os.WriteFile(tmpPath, []byte("atomic-final"), 0o644); err != nil {
		t.Fatalf("os.WriteFile tmp: %v", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		t.Fatalf("os.Rename atomic replace after SFTP disconnect grace: %v", err)
	}

	got, err := os.ReadFile(targetPath)
	if err != nil || string(got) != "atomic-final" {
		t.Fatalf("replaced file = %q, %v; want %q", got, err, "atomic-final")
	}

	// Restore transport: the resumable SSH connection reattaches and the
	// sibling exec channel must still be completely healthy.
	dialsBefore, _ := tr.counts()
	tr.setOffline(false)
	triggerProbe(probeCh)
	eventually(t, 5*time.Second, "resume transport reattach", func() bool {
		dials, _ := tr.counts()
		return dials > dialsBefore
	})

	// Complete the already-open sibling exec channel.
	if _, err := io.WriteString(sibIn, "continue\n"); err != nil {
		t.Fatalf("write sibling stdin after reattach: %v", err)
	}
	_ = sibIn.Close()
	if err := sibSess.Wait(); err != nil {
		t.Fatalf("sibling Wait after reattach: %v (out=%q)", err, sibOut.String())
	}
	if !strings.Contains(sibOut.String(), "SIBLING_DONE") {
		t.Fatalf("sibling stdout = %q, want SIBLING_DONE", sibOut.String())
	}

	// A new exec channel on the same SSH connection works too.
	execSess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("new exec NewSession after reattach: %v", err)
	}
	out, err := execSess.Output(simpleEchoCommand("EXEC_ALIVE"))
	_ = execSess.Close()
	if err != nil || !strings.Contains(string(out), "EXEC_ALIVE") {
		t.Fatalf("new exec after reattach: out=%q err=%v", out, err)
	}

	// The timed-out SFTP client channel is closed, while opening a fresh SFTP
	// client on the same SSH connection succeeds.
	eventually(t, 5*time.Second, "old SFTP client observes channel close", func() bool {
		_, err := sc.Stat(".")
		return err != nil
	})
	sc2, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatalf("fresh sftp.NewClient on surviving SSH conn: %v", err)
	}
	defer sc2.Close()
	if _, err := sc2.Stat("aborted-upload.bin"); err != nil {
		t.Fatalf("fresh SFTP client Stat: %v", err)
	}
}

func TestSFTPDisconnectBriefBlipResumes(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	srv, k := newAuthedServer(t, "")
	srv.sftpHome = home
	srv.sftpDisconnectGrace = 800 * time.Millisecond
	startNodeListener(t, srv)

	tr := newResumeTestTransport(srv)
	probeCh := make(chan struct{}, 1)
	cl := dialSSHOverResume(t, srv, tr, k, probeCh)

	sc, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	defer sc.Close()

	f, err := sc.Create("blip-upload.bin")
	if err != nil {
		t.Fatalf("sftp Create: %v", err)
	}
	if _, err := f.Write([]byte("part1-")); err != nil {
		t.Fatalf("sftp Write part1: %v", err)
	}

	// Brief disconnect shorter than sftpDisconnectGrace: wait for at least one
	// failed dial attempt (ensuring both sides saw the cut and OnTransport(false)
	// armed the timer), then restore immediately.
	dialsBefore, failsBefore := tr.counts()
	tr.setOffline(true)
	tr.cut()
	eventually(t, 3*time.Second, "brief blip observed by reconnect loop", func() bool {
		_, fails := tr.counts()
		return fails > failsBefore
	})

	tr.setOffline(false)
	triggerProbe(probeCh)
	eventually(t, 3*time.Second, "transport reattached within grace window", func() bool {
		dials, _ := tr.counts()
		return dials > dialsBefore
	})

	// Wait past the original grace duration to prove OnTransport(true) cancelled
	// the timer rather than letting it fire late.
	time.Sleep(srv.sftpDisconnectGrace + 150*time.Millisecond)

	if _, err := f.Write([]byte("part2")); err != nil {
		t.Fatalf("sftp Write part2 after brief blip: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("sftp Close after brief blip: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(home, "blip-upload.bin"))
	if err != nil || string(got) != "part1-part2" {
		t.Fatalf("uploaded file after brief blip = %q, %v; want %q", got, err, "part1-part2")
	}
}

func TestSFTPDisconnectWatchStoppedIgnoresOnTransport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var aborted atomic.Int32
		w := newSFTPDisconnectWatch(20*time.Millisecond, func() {
			aborted.Add(1)
		})
		t.Cleanup(w.stop)

		w.stop()
		w.mu.Lock()
		genAfterStop := w.gen
		w.mu.Unlock()

		// Calling onTransport(false) after stop() must NOT arm a timer or bump gen.
		w.onTransport(false)
		w.mu.Lock()
		timerAfter := w.timer
		genAfter := w.gen
		w.mu.Unlock()
		if timerAfter != nil {
			t.Fatal("onTransport(false) after stop() armed a timer")
		}
		if genAfter != genAfterStop {
			t.Fatalf("onTransport(false) after stop() mutated gen: got %d, want %d", genAfter, genAfterStop)
		}

		time.Sleep(40 * time.Millisecond)
		synctest.Wait()
		if got := aborted.Load(); got != 0 {
			t.Fatalf("abort called %d times after stop(), want 0", got)
		}
	})
}

func TestSFTPDisconnectWatchRepeatedDisconnectDoesNotResetTimer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		aborted := make(chan struct{}, 2)
		w := newSFTPDisconnectWatch(50*time.Millisecond, func() {
			aborted <- struct{}{}
		})
		t.Cleanup(w.stop)

		start := time.Now()
		w.onTransport(false)
		w.mu.Lock()
		origTimer := w.timer
		origGen := w.gen
		w.mu.Unlock()
		if origTimer == nil {
			t.Fatal("first onTransport(false) did not arm timer")
		}

		// Second onTransport(false) must be a no-op (must not replace timer or bump gen).
		w.onTransport(false)
		w.mu.Lock()
		sameTimer := w.timer == origTimer
		sameGen := w.gen == origGen
		w.mu.Unlock()
		if !sameTimer || !sameGen {
			t.Fatalf("repeated onTransport(false) reset timer/gen (sameTimer=%v, sameGen=%v)", sameTimer, sameGen)
		}

		// Repeated onTransport(false) pulses faster than grace must still allow the
		// original grace timer to fire promptly rather than extending the deadline.
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(300 * time.Millisecond)
		defer deadline.Stop()
		for {
			select {
			case <-aborted:
				if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
					t.Fatalf("abort fired after %v, want exact grace 50ms", elapsed)
				}
				return
			case <-ticker.C:
				w.onTransport(false)
			case <-deadline.C:
				t.Fatal("repeated onTransport(false) delayed/prevented abort beyond grace window")
			}
		}
	})
}

func TestSFTPDisconnectWatchStaleGenerationDoesNotAbort(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var aborted atomic.Int32
		w := newSFTPDisconnectWatch(5*time.Millisecond, func() {
			aborted.Add(1)
		})
		t.Cleanup(w.stop)

		// Deterministically trigger the stale-generation race inside the
		// synctest bubble: hold w.mu across timer expiration so the AfterFunc
		// goroutine is launched and parked on w.mu.Lock(), then advance w.gen
		// (as onTransport(true) does) while keeping w.stopped == false, and
		// release w.mu.
		//
		// Because sync.Mutex.Lock is not durably blocking in synctest, fake
		// time cannot advance past grace while the callback is blocked on
		// w.mu.Lock(), so the sleep shares the exact grace deadline. Go's
		// synctest runtime randomizes equal-deadline timer order, so if the
		// sleep wakes before timers.check pops w.timer, stop cleanly and
		// re-arm on the virtual clock (zero wall-clock wait).
		firedWhileLocked := false
		for range 64 {
			w.onTransport(false)
			w.mu.Lock()
			time.Sleep(5 * time.Millisecond)
			if w.timer != nil && !w.timer.Stop() {
				// Timer already fired; its callback goroutine is now parked on w.mu.Lock().
				w.gen++
				w.timer = nil
				firedWhileLocked = true
				w.mu.Unlock()
				break
			}
			w.timer = nil
			w.mu.Unlock()
		}
		if !firedWhileLocked {
			t.Fatal("failed to observe timer expiration while holding w.mu")
		}

		// Wait deterministically for the parked callback goroutine to acquire w.mu and exit.
		synctest.Wait()
		if got := aborted.Load(); got != 0 {
			t.Fatalf("stale-generation timer callback invoked abort %d times, want 0", got)
		}
		w.mu.Lock()
		stopped := w.stopped
		w.mu.Unlock()
		if stopped {
			t.Fatal("stale-generation timer callback marked watch as stopped")
		}
	})
}

type stalledSSHChannel struct {
	writeEntered chan struct{}
	enterOnce    sync.Once
	release      chan struct{}
	releaseOnce  sync.Once
	writeCalls   atomic.Int32
}

func newStalledSSHChannel() *stalledSSHChannel {
	return &stalledSSHChannel{
		writeEntered: make(chan struct{}),
		release:      make(chan struct{}),
	}
}

func (c *stalledSSHChannel) unblock() {
	c.releaseOnce.Do(func() { close(c.release) })
}

func (c *stalledSSHChannel) Read(p []byte) (int, error) {
	<-c.release
	return 0, io.EOF
}

func (c *stalledSSHChannel) Write(p []byte) (int, error) {
	c.writeCalls.Add(1)
	c.enterOnce.Do(func() { close(c.writeEntered) })
	<-c.release
	return 0, io.ErrClosedPipe
}

func (c *stalledSSHChannel) Close() error      { c.unblock(); return nil }
func (c *stalledSSHChannel) CloseWrite() error { return nil }
func (c *stalledSSHChannel) SendRequest(string, bool, []byte) (bool, error) {
	return false, nil
}
func (c *stalledSSHChannel) Stderr() io.ReadWriter { return io.Discard.(io.ReadWriter) }

var _ ssh.Channel = (*stalledSSHChannel)(nil)

func TestSFTPChannelConnAbortUnblocksAndRejectsWrites(t *testing.T) {
	t.Parallel()

	t.Run("post_abort_fast_path_never_enqueues_write", func(t *testing.T) {
		t.Parallel()
		// A closed abortCh with a buffered writeCh exercises the non-blocking
		// pre-check at the top of Write(): it must deterministically return
		// net.ErrClosed without ever sending onto writeCh.
		closed := make(chan struct{})
		close(closed)
		c := &sftpChannelConn{
			writeCh: make(chan sftpWriteReq, 64),
			abortCh: closed,
		}
		for i := 0; i < 64; i++ {
			n, err := c.Write([]byte("payload"))
			if n != 0 || !errors.Is(err, net.ErrClosed) {
				t.Fatalf("iter %d: Write after abort = (%d, %v), want (0, net.ErrClosed)", i, n, err)
			}
		}
		if got := len(c.writeCh); got != 0 {
			t.Fatalf("Write after abort enqueued %d requests onto writeCh, want 0", got)
		}
	})

	t.Run("post_abort_with_stalled_channel_returns_errclosed", func(t *testing.T) {
		t.Parallel()
		ch := newStalledSSHChannel()
		c := newSFTPChannelConn(ch)
		t.Cleanup(func() {
			ch.unblock()
			_ = c.Close()
		})

		c.abort(errSFTPDisconnected)
		done := make(chan error, 1)
		go func() {
			_, err := c.Write([]byte("after-abort"))
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Write after abort err = %v, want net.ErrClosed", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Write after abort blocked instead of returning net.ErrClosed")
		}
		if got := ch.writeCalls.Load(); got != 0 {
			t.Fatalf("underlying channel Write called %d times after abort, want 0", got)
		}
	})

	t.Run("concurrent_abort_unblocks_blocked_writes", func(t *testing.T) {
		t.Parallel()
		ch := newStalledSSHChannel()
		c := newSFTPChannelConn(ch)
		t.Cleanup(func() {
			ch.unblock()
			_ = c.Close()
		})

		// Writer 1 enters ch.Write and blocks waiting on req.done.
		err1 := make(chan error, 1)
		go func() {
			_, err := c.Write([]byte("in-flight"))
			err1 <- err
		}()
		select {
		case <-ch.writeEntered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for writer 1 to enter underlying ch.Write")
		}

		// Writer 2 blocks trying to send onto unbuffered writeCh while writeLoop is stuck.
		err2 := make(chan error, 1)
		go func() {
			_, err := c.Write([]byte("waiting-on-writeCh"))
			err2 <- err
		}()
		time.Sleep(15 * time.Millisecond)

		// Concurrent abort must immediately unblock both writers with net.ErrClosed.
		c.abort(errSFTPDisconnected)

		for idx, chErr := range []chan error{err1, err2} {
			select {
			case err := <-chErr:
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("writer %d err = %v, want net.ErrClosed", idx+1, err)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatalf("writer %d deadlocked after concurrent abort()", idx+1)
			}
		}
	})
}
