package server

import (
	"bytes"
	"strings"
	"testing"

	"tunn.sh/internal/mesh"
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
tinybox   linux/amd64      ssh -J tunn.sh tinybox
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

// The node note (M5-D7) is an extra column: online rows show platform + note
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

gpu-1   linux/amd64   gpu: training   ssh -J tunn.sh gpu-1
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

tinybox   linux/amd64   ssh -J tunn.sh tinybox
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
