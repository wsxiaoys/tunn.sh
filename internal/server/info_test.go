package server

import (
	"bytes"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func TestWriteInfo(t *testing.T) {
	s := &Server{Public: ParsePublic("tunn.sh")}
	admin := store.Member{Name: "admin", Key: "a", Access: store.Access{Admin: true}}
	tinybox := store.Member{Name: "tinybox", Key: "t", Access: store.Access{Node: true}}
	mac := store.Member{Name: "mac", Key: "m", Access: store.Access{Node: true, Reachable: true}}
	room := store.Room{ID: "hazy-gecko-59", Members: []store.Member{admin, tinybox, mac}}
	online := []mesh.NodeInfo{{Name: "tinybox", Key: "t", Platform: "linux/amd64", Shell: "herdr",
		Apps: []proto.App{{ID: "ovis", Port: 7317, Version: "0.5.4"}}}}

	var b bytes.Buffer
	s.writeInfo(&b, room, admin, online)
	want := `room hazy-gecko-59 · you are admin

mac                    offline
tinybox (ovis/0.5.4)   linux/amd64   ssh -J tunn.sh tinybox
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
	if want := "room hazy-gecko-59 · you are mac · nodes you can reach\n\nnone: an admin can make nodes reachable by other nodes\n"; b.String() != want {
		t.Errorf("unreachable info:\n%q", b.String())
	}
}
