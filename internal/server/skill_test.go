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
	t.Parallel()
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
	if code := s.cmdSkill(fake, nil); code != 0 {
		t.Fatalf("cmdSkill = %d, want 0", code)
	}
	got := fake.out.String()
	if want := skill.Snippet(room.ID); got != want {
		t.Errorf("cmdSkill served:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(got, "$HOME/.agents/skills/tunn") {
		t.Errorf("skill snippet does not install the shared skill:\n%s", got)
	}

	// --ps1 serves the PowerShell installer.
	psFake := &keyedSession{pk: adminPK}
	if code := s.cmdSkill(psFake, []string{"--ps1"}); code != 0 {
		t.Fatalf("cmdSkill --ps1 = %d, want 0 (stderr %q)", code, psFake.err.String())
	}
	if got, want := psFake.out.String(), skill.SnippetPS1(room.ID); got != want {
		t.Errorf("cmdSkill --ps1 mismatch:\n%s\nwant:\n%s", got, want)
	}

	// Unknown flag returns exit 2 with usage.
	badFake := &keyedSession{pk: adminPK}
	if code := s.cmdSkill(badFake, []string{"--nope"}); code != 2 {
		t.Fatalf("cmdSkill --nope = %d, want 2", code)
	}
	if !strings.Contains(badFake.err.String(), "usage: skill [--ps1]") {
		t.Errorf("cmdSkill --nope stderr = %q", badFake.err.String())
	}
}

// A key that is in no room is refused: there is no room for the skill to name.
func TestCmdSkillUnknownKey(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	pk, _ := sessionKeyPair(t)
	fake := &keyedSession{pk: pk}
	if code := s.cmdSkill(fake, nil); code == 0 {
		t.Fatalf("cmdSkill allowed a key in no room")
	}
	if !strings.Contains(fake.err.String(), "not in a room") {
		t.Errorf("refusal message: %q", fake.err.String())
	}
}

func TestCmdSSHConfigPS1(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh:2222"), clients: newClientSet()}

	dialSess := &keyedSession{}
	if code := s.cmdSSHConfig(dialSess, []string{"--ps1"}); code != 0 {
		t.Fatalf("cmdSSHConfig --ps1 = %d, want 0 (stderr %q)", code, dialSess.err.String())
	}
	if got := dialSess.out.String(); !strings.Contains(got, "_install-ssh-config --relay 'tunn.sh' --port '2222'") {
		t.Errorf("cmdSSHConfig --ps1 unexpected:\n%s", got)
	}

	jumpSess := &keyedSession{}
	if code := s.cmdSSHConfig(jumpSess, []string{"--ps1", "--dial=false"}); code != 0 {
		t.Fatalf("cmdSSHConfig --ps1 --dial=false = %d, want 0 (stderr %q)", code, jumpSess.err.String())
	}
	if got, want := jumpSess.out.String(), sshconfig.SnippetPS1("tunn.sh", "2222", ""); got != want {
		t.Errorf("cmdSSHConfig --ps1 --dial=false mismatch:\n%s\nwant:\n%s", got, want)
	}

	badSess := &keyedSession{}
	if code := s.cmdSSHConfig(badSess, []string{"--nope"}); code != 2 {
		t.Fatalf("cmdSSHConfig --nope = %d, want 2", code)
	}
	if !strings.Contains(badSess.err.String(), "usage: ssh-config [--dial=false] [--ps1]") {
		t.Errorf("cmdSSHConfig --nope stderr = %q", badSess.err.String())
	}
}
