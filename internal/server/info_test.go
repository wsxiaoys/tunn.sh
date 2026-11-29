package server

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

func TestWriteInfo(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Admin: true}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin

mac       offline

tinybox   linux/amd64      ssh tunn.sh+tinybox
`
	if b.String() != want {
		t.Errorf("admin info:\n%s\nwant:\n%s", b.String(), want)
	}

	// A node sees only what it can reach.
	b.Reset()
	s.writeInfo(&b, room, tinybox, online)
	want = `room hazy-gecko-59 · you are tinybox · nodes you can reach

mac   offline
`
	if b.String() != want {
		t.Errorf("node info:\n%q\nwant:\n%q", b.String(), want)
	}

	b.Reset()
	s.writeInfo(&b, room, mac, online)
	want = "room hazy-gecko-59 · you are mac · nodes you can reach\n\n" +
		"none: an admin can make nodes reachable by other nodes\n"
	if b.String() != want {
		t.Errorf("unreachable info:\n%q", b.String())
	}
}

// An online node's line ends with the region of the edge holding its
// tunnel; a node held by an edge without a region shows none, and the edge
// id is never printed.
func TestWriteInfoRegion(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Admin: true}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{
		{Name: "tinybox", Key: "t", Platform: "linux/amd64", EdgeID: "8d96660a327998-1a2b", Region: "sin"},
		{Name: "mac", Key: "m", Platform: "darwin/arm64", EdgeID: "localhost-3c4d"},
	}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin

mac       darwin/arm64      ssh tunn.sh+mac

tinybox   linux/amd64       ssh tunn.sh+tinybox · sin
`
	if b.String() != want {
		t.Errorf("region info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// The node note is an extra column: online rows show platform + note
// + command, offline rows show offline + note.
func TestWriteInfoNotes(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Admin: true}}
	gpu := store.Member{Name: "gpu-1", Key: "g", Access: store.Access{Node: true, Reachable: true}, Note: "gpu: training"}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}, Note: "laptop: light work"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, gpu, mac}}
	online := []mesh.NodeInfo{{Name: "gpu-1", Key: "g", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin

gpu-1   linux/amd64   gpu: training   ssh tunn.sh+gpu-1

mac     offline       laptop: light work
`
	if b.String() != want {
		t.Errorf("notes info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A note longer than the inline column moves onto its own wrapped line, so
// the ssh command keeps its place on the node's line.
func TestWriteInfoLongNoteWraps(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Admin: true}}
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true},
		Note: "this is a remote computer california mostly used as a test box"}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin

tinybox   linux/amd64   ssh tunn.sh+tinybox
  this is a remote computer california mostly used as a test box
`
	if b.String() != want {
		t.Errorf("long note info:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A note up to store.MaxNote (240) is shown in full, wrapped under its node.
func TestWriteInfoMaxLengthNote(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Admin: true}}
	note := strings.Repeat("x", store.MaxNote)
	tiny := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true, Reachable: true}, Note: note}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tiny}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64"}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	var got []string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(l, "  ") {
			got = append(got, l[2:])
		}
	}
	if joined := strings.Join(got, ""); joined != note {
		t.Errorf("full note not shown (%d/%d runes):\n%s", len([]rune(joined)), store.MaxNote, b.String())
	}
}

// fakeSession is an ssh.Session that only captures stdout and stderr. The
// remaining methods are promoted from the embedded (nil) interface and never
// called.
type fakeSession struct {
	ssh.Session
	out bytes.Buffer
	err bytes.Buffer
}

func (f *fakeSession) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *fakeSession) Stderr() io.ReadWriter       { return &f.err }

// cmdSSHConfig serves the dial block by default (a ProxyCommand that runs the
// tunn dial agent), the ProxyJump block with --no-dial, and rejects any other
// flag (notably the removed --dial).
func TestCmdSSHConfig(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	fake := &fakeSession{}
	if code := s.cmdSSHConfig(fake, nil); code != 0 {
		t.Fatalf("cmdSSHConfig = %d, want 0", code)
	}
	got := fake.out.String()
	for _, want := range []string{
		sshconfig.BlockStart,
		"Host tunn.sh+*",
		"  ProxyCommand sh -c ",
		"dial --relay tunn.sh",
		"ssh-config | sh",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("default ssh-config snippet missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "IdentityFile") {
		t.Errorf("a non-node installer must not pin an identity:\n%s", got)
	}

	// --no-dial: the ProxyJump block.
	plain := &fakeSession{}
	if code := s.cmdSSHConfig(plain, []string{"--no-dial"}); code != 0 {
		t.Fatalf("--no-dial cmdSSHConfig = %d, want 0", code)
	}
	if !strings.Contains(plain.out.String(), "  ProxyJump tunn.sh") {
		t.Errorf("--no-dial snippet missing the ProxyJump:\n%s", plain.out.String())
	}
	if strings.Contains(plain.out.String(), "ProxyCommand") {
		t.Errorf("--no-dial must not write a ProxyCommand:\n%s", plain.out.String())
	}

	// --dial was removed: usage error, exit 2.
	bad := &fakeSession{}
	if code := s.cmdSSHConfig(bad, []string{"--dial"}); code != 2 {
		t.Fatalf("--dial cmdSSHConfig = %d, want 2", code)
	}
	if !strings.Contains(bad.err.String(), "usage") {
		t.Errorf("--dial error: %q", bad.err.String())
	}
}
