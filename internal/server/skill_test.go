package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"strings"
	"testing"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/skill"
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

// sessionKeyPair returns a fresh key and its store form.
func sessionKeyPair(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pk, store.KeyString(pk)
}

// A room member that is not a node gets the room's skill: `ssh tunn.sh skill |
// sh` works on an admin machine with no tunn binary (M12).
func TestCmdSkill(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	fake := &keyedSession{pk: adminPK}
	if code := s.cmdSkill(fake); code != 0 {
		t.Fatalf("cmdSkill = %d, want 0", code)
	}
	got := fake.out.String()
	if want := skill.Snippet(room.ID); got != want {
		t.Errorf("cmdSkill served:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(got, "$HOME/.agents/skills/tunn") {
		t.Errorf("skill snippet does not install the shared skill:\n%s", got)
	}
}

// A key that is in no room is refused: there is no room for the skill to name.
func TestCmdSkillUnknownKey(t *testing.T) {
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	pk, _ := sessionKeyPair(t)
	fake := &keyedSession{pk: pk}
	if code := s.cmdSkill(fake); code == 0 {
		t.Fatalf("cmdSkill allowed a key in no room")
	}
	if !strings.Contains(fake.err.String(), "not in a room") {
		t.Errorf("refusal message: %q", fake.err.String())
	}
}
