package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
)

type syncReply struct {
	Build string `json:"build"`
	Skill string `json:"skill"`
}

// cmdSync returns, for a keyed room member, the client sha256 for the asked
// platform and the room's agent skill — the payload the caller's background
// sync applies.
func TestCmdSync(t *testing.T) {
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
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn-linux-amd64")
	if err := os.WriteFile(bin, []byte("fake tunn client\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh"), clients: cs}

	fake := &keyedSession{pk: adminPK}
	if code := s.cmdSync(fake, []string{"linux/amd64"}); code != 0 {
		t.Fatalf("cmdSync = %d, want 0 (stderr %q)", code, fake.err.String())
	}
	var got syncReply
	if err := json.Unmarshal(fake.out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", fake.out.String(), err)
	}
	if want := cs.byPlatform["linux/amd64"].sum(); got.Build != want || got.Build == "" {
		t.Errorf("build = %q, want %q", got.Build, want)
	}
	if got.Skill != skill.Markdown(room.ID) {
		t.Errorf("skill = %q, want the room skill", got.Skill)
	}

	// A platform the server does not serve: empty build, the skill still comes.
	fake = &keyedSession{pk: adminPK}
	if code := s.cmdSync(fake, []string{"plan9/mips"}); code != 0 {
		t.Fatalf("unknown platform: code = %d, want 0", code)
	}
	got = syncReply{}
	if err := json.Unmarshal(fake.out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", fake.out.String(), err)
	}
	if got.Build != "" {
		t.Errorf("unknown platform build = %q, want empty", got.Build)
	}
	if got.Skill != skill.Markdown(room.ID) {
		t.Errorf("unknown platform skill = %q, want the room skill", got.Skill)
	}
}

// A key that is in no room is refused, exactly as cmdSkill/cmdDownload refuse
// it; a bad argument count is a usage error.
func TestCmdSyncAuth(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh"), clients: newClientSet()}
	pk, _ := sessionKeyPair(t)
	fake := &keyedSession{pk: pk}
	if code := s.cmdSync(fake, []string{"linux/amd64"}); code == 0 {
		t.Fatal("cmdSync allowed a key in no room")
	}
	if !strings.Contains(fake.err.String(), "not in a room") {
		t.Errorf("refusal message: %q", fake.err.String())
	}
}

func TestCmdSyncUsage(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	if _, err := st.CreateRoom(adminKey); err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh"), clients: newClientSet()}
	fake := &keyedSession{pk: adminPK}
	if code := s.cmdSync(fake, nil); code != 2 {
		t.Fatalf("cmdSync with no platform = %d, want 2", code)
	}
	if !strings.Contains(fake.err.String(), "usage") {
		t.Errorf("usage message: %q", fake.err.String())
	}
}
