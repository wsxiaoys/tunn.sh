//go:build cgo

package main

import (
	"context"
	"sync/atomic"
	"testing"

	"tunn.sh/internal/dial"
)

// TestRoomWatchStartDartRejectsBadPortAndUninitializedAPI verifies that
// tunn_room_watch_start rejects port == 0 and an uninitialized Dart Native API
// synchronously with {"error":...} before starting or dialing a watch.
func TestRoomWatchStartDartRejectsBadPortAndUninitializedAPI(t *testing.T) {
	key, _ := testKeyPEM(t)

	origRunner := roomWatchRunner
	t.Cleanup(func() { roomWatchRunner = origRunner })
	var dialed atomic.Int32
	roomWatchRunner = func(ctx context.Context, _ dial.RelayClientConfig, _ func([]byte)) error {
		dialed.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}

	// Ensure dartAPIInit starts false for this test and restore afterward.
	dartAPIMu.Lock()
	origInit := dartAPIInit
	dartAPIInit = false
	dartAPIMu.Unlock()
	t.Cleanup(func() {
		dartAPIMu.Lock()
		dartAPIInit = origInit
		dartAPIMu.Unlock()
	})

	// Uninitialized Dart API with a non-zero port must fail synchronously.
	got := decodeReply(t, roomWatchStartDart("127.0.0.1:22", "tunn", key, "", 42, nil))
	if got["error"] == nil {
		if id, _ := got["id"].(string); id != "" {
			roomWatchStop(id)
		}
		t.Fatalf("uninitialized dartAPI = %v, want synchronous error", got)
	}

	// port == 0 must fail synchronously even if the Dart API is initialized.
	dartAPIMu.Lock()
	dartAPIInit = true
	dartAPIMu.Unlock()
	got = decodeReply(t, roomWatchStartDart("127.0.0.1:22", "tunn", key, "", 0, nil))
	if got["error"] == nil {
		if id, _ := got["id"].(string); id != "" {
			roomWatchStop(id)
		}
		t.Fatalf("port == 0 = %v, want synchronous error", got)
	}

	if dialed.Load() != 0 {
		t.Fatalf("roomWatchRunner was invoked %d times, want 0", dialed.Load())
	}
}

// TestDartCObjectValueSize verifies tunn_dart_cobject_t.value is at least as
// large as the 64-bit Dart SDK's 40-byte Dart_CObject value union.
func TestDartCObjectValueSize(t *testing.T) {
	if got := dartCObjectValueSize(); got < 40 {
		t.Fatalf("sizeof(tunn_dart_cobject_t.value) = %d, want >= 40", got)
	}
}
