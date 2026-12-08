package server

import (
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

func TestInviteTakenKeyErrorCopy(t *testing.T) {
	t.Parallel()
	s, err := New(Config{HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	key := testKey(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	if got := s.inviteRoomID(store.ErrKeyTaken, key); got != room.ID {
		t.Fatalf("inviteRoomID(ErrKeyTaken) = %q; want %q", got, room.ID)
	}
	reason := inviteReason(store.ErrKeyTaken, room.ID)
	if !strings.Contains(reason, "room "+room.ID) || !strings.Contains(reason, "to release the key") {
		t.Fatalf("inviteReason(ErrKeyTaken, %q) = %q; want room id and release hint", room.ID, reason)
	}

	if got := s.inviteRoomID(pair.ErrDenied, key); got != "" {
		t.Fatalf("inviteRoomID(ErrDenied) = %q; want empty", got)
	}

	if _, err := s.Mesh.Store.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if got := s.inviteRoomID(store.ErrKeyTaken, key); got != "" {
		t.Fatalf("inviteRoomID after CloseRoom = %q; want empty", got)
	}
	if got := s.inviteRoomID(store.ErrKeyTaken, testKey(t)); got != "" {
		t.Fatalf("inviteRoomID(unknown key) = %q; want empty", got)
	}
	const wantFallback = "this machine's key already belongs to another room"
	if got := inviteReason(store.ErrKeyTaken, ""); got != wantFallback {
		t.Fatalf("inviteReason(ErrKeyTaken, \"\") = %q; want %q", got, wantFallback)
	}
}
