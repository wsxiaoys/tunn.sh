package mesh

import (
	"slices"
	"testing"

	"tunn.sh/internal/store"
)

func TestOnRoomChangedMultipleHooks(t *testing.T) {
	t.Parallel()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := New(st)

	var order []string
	m.OnRoomChanged(nil) // ignored safely
	m.OnRoomChanged(func(roomID string) { order = append(order, "first:"+roomID) })
	m.OnRoomChanged(func(roomID string) { order = append(order, "second:"+roomID) })

	m.notifyRoomChanged("room-1")
	m.notifyRoomChanged("")

	want := []string{"first:room-1", "second:room-1", "first:", "second:"}
	if !slices.Equal(order, want) {
		t.Fatalf("hook invocation order = %v, want %v", order, want)
	}
}
