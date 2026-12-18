package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"charm.land/ssh"
	"github.com/pkg/sftp"

	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
)

const skillsUser = "skills"

func (s *Server) skillsTarget() string {
	host := s.Public.Host
	if host == "" {
		host = "tunn.sh"
	}
	return skillsUser + "@" + host
}

func sessionNewline(sess ssh.Session) string {
	if _, _, isPty := sess.Pty(); isPty {
		return "\r\n"
	}
	return "\n"
}

// checkSkillsAccess enforces room membership and rejects paired apps for the
// skills@ SFTP/SCP/session surface. Room device keys (KindSSH) and node keys
// (KindNode) are allowed.
func (s *Server) checkSkillsAccess(sess ssh.Session, res store.LookupResult, ok bool) bool {
	nl := sessionNewline(sess)
	if !ok {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)%s", nl)
		_ = sess.Exit(1)
		return false
	}
	if res.IsApp() {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s); it may not access %s (an app is access-only: it may run info, resolve, punch, relay, signal, diag, push, and ssh -J to a node)%s",
			res.Name(), s.skillsTarget(), nl)
		_ = sess.Exit(1)
		return false
	}
	return true
}

func (s *Server) writeSkillsUsage(w io.Writer, nl string) {
	lines := []string{
		"tunn.sh — agent skills for your room (read-only SFTP/SCP).",
		"",
		"Available skills:",
		"  tunn   reach and operate the machines in your tunn.sh room",
		"",
		"Install or refresh:",
		"  " + s.Public.SkillSCP(),
	}
	for _, line := range lines {
		fmt.Fprintf(w, "%s%s", line, nl)
	}
}

// handleSkillsSession serves non-SFTP sessions for `skills@<host>`:
// legacy SCP source mode (`scp -f ...`) and usage/help.
func (s *Server) handleSkillsSession(sess ssh.Session, res store.LookupResult, ok bool) {
	if !s.checkSkillsAccess(sess, res, ok) {
		return
	}
	nl := sessionNewline(sess)
	args := sess.Command()
	if len(args) == 0 {
		s.writeSkillsUsage(sess, nl)
		_ = sess.Exit(0)
		return
	}
	switch args[0] {
	case "scp":
		code := s.serveSkillSCP(sess, res.Room.ID, args[1:])
		_ = sess.Exit(code)
	case "help", "--help", "-h":
		s.writeSkillsUsage(sess, nl)
		_ = sess.Exit(0)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown command %q%s%s", args[0], nl, nl)
		s.writeSkillsUsage(sess.Stderr(), nl)
		_ = sess.Exit(2)
	}
}

// handleSFTP serves the read-only in-memory skills filesystem over SFTP for
// `skills@<host>` (used by modern `scp -r skills@tunn.sh:tunn ~/.agents/skills/`
// and `sftp skills@tunn.sh`).
func (s *Server) handleSFTP(sess ssh.Session) {
	res, ok, refused := s.refusedAtDoor(sess)
	if refused {
		return
	}
	if sess.User() != skillsUser {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: sftp is only available for %s\n", s.skillsTarget())
		_ = sess.Exit(1)
		return
	}
	if !s.checkSkillsAccess(sess, res, ok) {
		return
	}
	fsys := newSkillFS(res.Room.ID)
	srv := sftp.NewRequestServer(sftpNoClose{sess}, fsys.handlers())
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		_ = sess.Exit(1)
		return
	}
	_ = sess.Exit(0)
}

type sftpNoClose struct{ io.ReadWriter }

func (sftpNoClose) Close() error { return nil }

// ── in-memory read-only SFTP filesystem ────────────────────────────────────

type skillFS struct {
	content []byte
	modTime time.Time
}

func newSkillFS(room string) *skillFS {
	return &skillFS{
		content: []byte(skill.Markdown(room)),
		modTime: time.Now().UTC(),
	}
}

func (f *skillFS) handlers() sftp.Handlers {
	return sftp.Handlers{
		FileGet:  f,
		FilePut:  f,
		FileCmd:  f,
		FileList: f,
	}
}

func cleanSkillPath(p string) string {
	return path.Clean("/" + p)
}

func (f *skillFS) dirInfo(name string) os.FileInfo {
	return skillFileInfo{
		name:    name,
		mode:    fs.ModeDir | 0o755,
		modTime: f.modTime,
	}
}

func (f *skillFS) fileInfo() os.FileInfo {
	return skillFileInfo{
		name:    "SKILL.md",
		size:    int64(len(f.content)),
		mode:    0o644,
		modTime: f.modTime,
	}
}

func (f *skillFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	switch cleanSkillPath(r.Filepath) {
	case "/tunn/SKILL.md":
		return bytes.NewReader(f.content), nil
	case "/", "/tunn":
		return nil, sftp.ErrSSHFxFailure
	default:
		return nil, os.ErrNotExist
	}
}

func (f *skillFS) Filewrite(*sftp.Request) (io.WriterAt, error) {
	return nil, sftp.ErrSSHFxPermissionDenied
}

func (f *skillFS) Filecmd(*sftp.Request) error {
	return sftp.ErrSSHFxPermissionDenied
}

func (f *skillFS) stat(p string) (sftp.ListerAt, error) {
	switch cleanSkillPath(p) {
	case "/":
		return skillLister{f.dirInfo("/")}, nil
	case "/tunn":
		return skillLister{f.dirInfo("tunn")}, nil
	case "/tunn/SKILL.md":
		return skillLister{f.fileInfo()}, nil
	default:
		return nil, os.ErrNotExist
	}
}

func (f *skillFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		switch cleanSkillPath(r.Filepath) {
		case "/":
			return skillLister{f.dirInfo("tunn")}, nil
		case "/tunn":
			return skillLister{f.fileInfo()}, nil
		case "/tunn/SKILL.md":
			return nil, sftp.ErrSSHFxFailure
		default:
			return nil, os.ErrNotExist
		}
	case "Stat":
		return f.stat(r.Filepath)
	case "Readlink":
		return nil, sftp.ErrSSHFxOpUnsupported
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

func (f *skillFS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	return f.stat(r.Filepath)
}

func (f *skillFS) RealPath(p string) (string, error) {
	return cleanSkillPath(p), nil
}

type skillLister []os.FileInfo

func (l skillLister) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if offset+int64(n) >= int64(len(l)) {
		return n, io.EOF
	}
	return n, nil
}

type skillFileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func (fi skillFileInfo) Name() string       { return fi.name }
func (fi skillFileInfo) Size() int64        { return fi.size }
func (fi skillFileInfo) Mode() fs.FileMode  { return fi.mode }
func (fi skillFileInfo) ModTime() time.Time { return fi.modTime }
func (fi skillFileInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi skillFileInfo) Sys() any           { return nil }

// ── legacy SCP source mode (`scp -f`) ──────────────────────────────────────

type scpOpts struct {
	from      bool
	to        bool
	recursive bool
	preserve  bool
	targets   []string
}

func parseSCPArgs(args []string) (scpOpts, error) {
	var o scpOpts
	stopFlags := false
	for _, a := range args {
		if !stopFlags && a == "--" {
			stopFlags = true
			continue
		}
		if !stopFlags && strings.HasPrefix(a, "-") && len(a) > 1 {
			for _, ch := range a[1:] {
				switch ch {
				case 'f':
					o.from = true
				case 't':
					o.to = true
				case 'r':
					o.recursive = true
				case 'p':
					o.preserve = true
				case 'q', 'v', 'd':
					// accepted no-op flags
				default:
					return o, fmt.Errorf("unsupported scp flag -%c", ch)
				}
			}
			continue
		}
		o.targets = append(o.targets, a)
	}
	return o, nil
}

func (s *Server) serveSkillSCP(sess ssh.Session, room string, args []string) int {
	opts, err := parseSCPArgs(args)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if opts.to {
		scpSendError(sess, "tunn.sh: skills are read-only")
		return 1
	}
	if !opts.from {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: unsupported scp mode (read-only)")
		return 1
	}
	if len(opts.targets) == 0 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: scp: missing path")
		return 1
	}

	br := bufio.NewReader(sess)
	if err := scpReadAck(br); err != nil {
		return 1
	}

	content := []byte(skill.Markdown(room))
	modTime := time.Now().UTC()

	for _, raw := range opts.targets {
		switch cleanSkillPath(raw) {
		case "/tunn/SKILL.md":
			if err := scpSendFile(sess, br, "SKILL.md", content, modTime, opts.preserve); err != nil {
				return 1
			}
		case "/tunn":
			if !opts.recursive {
				scpSendError(sess, fmt.Sprintf("scp: %s: not a regular file", raw))
				return 1
			}
			if err := scpSendDirStart(sess, br, "tunn", modTime, opts.preserve); err != nil {
				return 1
			}
			if err := scpSendFile(sess, br, "SKILL.md", content, modTime, opts.preserve); err != nil {
				return 1
			}
			if err := scpSendDirEnd(sess, br); err != nil {
				return 1
			}
		case "/":
			if !opts.recursive {
				scpSendError(sess, fmt.Sprintf("scp: %s: not a regular file", raw))
				return 1
			}
			if err := scpSendDirStart(sess, br, ".", modTime, opts.preserve); err != nil {
				return 1
			}
			if err := scpSendDirStart(sess, br, "tunn", modTime, opts.preserve); err != nil {
				return 1
			}
			if err := scpSendFile(sess, br, "SKILL.md", content, modTime, opts.preserve); err != nil {
				return 1
			}
			if err := scpSendDirEnd(sess, br); err != nil {
				return 1
			}
			if err := scpSendDirEnd(sess, br); err != nil {
				return 1
			}
		default:
			scpSendError(sess, fmt.Sprintf("scp: %s: No such file or directory", raw))
			return 1
		}
	}
	return 0
}

func scpReadAck(r *bufio.Reader) error {
	b, err := r.ReadByte()
	if err != nil {
		return err
	}
	switch b {
	case 0:
		return nil
	case 1, 2:
		msg, _ := r.ReadSlice('\n')
		return fmt.Errorf("scp client error: %s", strings.TrimSpace(string(msg)))
	default:
		return fmt.Errorf("scp protocol error: unexpected byte %d", b)
	}
}

func scpSendError(w io.Writer, msg string) {
	_, _ = fmt.Fprintf(w, "\x01%s\n", msg)
}

func scpSendTime(w io.Writer, r *bufio.Reader, modTime time.Time) error {
	ts := modTime.Unix()
	if _, err := fmt.Fprintf(w, "T%d 0 %d 0\n", ts, ts); err != nil {
		return err
	}
	return scpReadAck(r)
}

func scpSendDirStart(w io.Writer, r *bufio.Reader, name string, modTime time.Time, preserve bool) error {
	if preserve {
		if err := scpSendTime(w, r, modTime); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "D0755 0 %s\n", name); err != nil {
		return err
	}
	return scpReadAck(r)
}

func scpSendDirEnd(w io.Writer, r *bufio.Reader) error {
	if _, err := io.WriteString(w, "E\n"); err != nil {
		return err
	}
	return scpReadAck(r)
}

func scpSendFile(w io.Writer, r *bufio.Reader, name string, data []byte, modTime time.Time, preserve bool) error {
	if preserve {
		if err := scpSendTime(w, r, modTime); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "C0644 %d %s\n", len(data), name); err != nil {
		return err
	}
	if err := scpReadAck(r); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if _, err := w.Write([]byte{0}); err != nil {
		return err
	}
	return scpReadAck(r)
}
