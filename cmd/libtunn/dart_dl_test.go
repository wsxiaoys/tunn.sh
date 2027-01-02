//go:build cgo

package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"tunn.sh/internal/tnet"
)

// TestRoomWatchStartDartRejectsBadPortAndUninitializedAPI verifies that
// tunn_room_watch_start rejects port == 0 and an uninitialized Dart Native API
// synchronously with {"error":...} before starting or dialing a watch.
func TestRoomWatchStartDartRejectsBadPortAndUninitializedAPI(t *testing.T) {
	key, _ := testKeyPEM(t)

	origRunner := roomWatchRunner
	t.Cleanup(func() { roomWatchRunner = origRunner })
	var dialed atomic.Int32
	roomWatchRunner = func(ctx context.Context, _ *tnet.Client, _ func([]byte)) error {
		dialed.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}

	// Ensure dartAPIInit starts false for this test and restore afterward.
	origInit := dartAPIInit.Swap(false)
	t.Cleanup(func() {
		dartAPIInit.Store(origInit)
	})

	// Uninitialized Dart API with a non-zero port must fail synchronously.
	got := decodeReply(t, roomWatchStartDart("127.0.0.1:22", key, "", 42, nil))
	if got["error"] != "room watch: dart api not initialized" {
		if id, _ := got["id"].(string); id != "" {
			roomWatchStop(id)
		}
		t.Fatalf("uninitialized dartAPI = %v, want room watch: dart api not initialized", got)
	}

	// port == 0 must fail synchronously even if the Dart API is initialized.
	dartAPIInit.Store(true)
	got = decodeReply(t, roomWatchStartDart("127.0.0.1:22", key, "", 0, nil))
	if got["error"] != "room watch: invalid port" {
		if id, _ := got["id"].(string); id != "" {
			roomWatchStop(id)
		}
		t.Fatalf("port == 0 = %v, want room watch: invalid port", got)
	}

	if dialed.Load() != 0 {
		t.Fatalf("roomWatchRunner was invoked %d times, want 0", dialed.Load())
	}
}

// TestPairStartDartRejectsBadPortAndUninitializedAPI verifies that
// tunn_pair_start rejects port == 0 and an uninitialized Dart Native API
// synchronously with {"error":...} before starting any pairing handshake.
func TestPairStartDartRejectsBadPortAndUninitializedAPI(t *testing.T) {
	key, _ := testKeyPEM(t)

	origRunner := pairRunner
	t.Cleanup(func() { pairRunner = origRunner })
	var started atomic.Int32
	pairRunner = func(ctx context.Context, _ *tnet.Client, _ tnet.PairOptions) (tnet.Status, error) {
		started.Add(1)
		<-ctx.Done()
		return tnet.Status{}, ctx.Err()
	}

	origInit := dartAPIInit.Swap(false)
	t.Cleanup(func() {
		dartAPIInit.Store(origInit)
	})

	// Uninitialized Dart API with a non-zero port must fail synchronously.
	got := decodeReply(t, pairStartDart("https://app.tunn.sh/#t=tok", key, "iphone", 42, nil))
	if got["error"] != "pair: dart api not initialized" {
		if id, _ := got["id"].(string); id != "" {
			pairStop(id)
		}
		t.Fatalf("uninitialized dartAPI = %v, want pair: dart api not initialized", got)
	}

	// port == 0 must fail synchronously even if the Dart API is initialized.
	dartAPIInit.Store(true)
	got = decodeReply(t, pairStartDart("https://app.tunn.sh/#t=tok", key, "iphone", 0, nil))
	if got["error"] != "pair: invalid port" {
		if id, _ := got["id"].(string); id != "" {
			pairStop(id)
		}
		t.Fatalf("port == 0 = %v, want pair: invalid port", got)
	}

	if started.Load() != 0 {
		t.Fatalf("pairRunner was invoked %d times, want 0", started.Load())
	}
}

// TestDartCObjectLayout verifies tunn_dart_cobject_t sizes and as_typed_data
// field offsets match the Dart SDK's dart_native_api.h ABI on 64-bit targets.
func TestDartCObjectLayout(t *testing.T) {
	t.Parallel()
	layout := dartCObjectLayout()
	if layout.valueSize < 40 {
		t.Fatalf("sizeof(tunn_dart_cobject_t.value) = %d, want >= 40", layout.valueSize)
	}
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if layout.valueOffset != 8 {
			t.Fatalf("offsetof(value) = %d, want 8", layout.valueOffset)
		}
		if layout.tdTypeOffset != 8 {
			t.Fatalf("offsetof(value.as_typed_data.type) = %d, want 8", layout.tdTypeOffset)
		}
		if layout.tdLengthOffset != 16 {
			t.Fatalf("offsetof(value.as_typed_data.length) = %d, want 16", layout.tdLengthOffset)
		}
		if layout.tdValuesOffset != 24 {
			t.Fatalf("offsetof(value.as_typed_data.values) = %d, want 24", layout.tdValuesOffset)
		}
		if layout.cobjectSize < 48 {
			t.Fatalf("sizeof(tunn_dart_cobject_t) = %d, want >= 48", layout.cobjectSize)
		}
	}
}

// TestDartAPIConcurrentPostAndInit exercises lock-free dartAPIInit reads from
// postDartBytes, postDartString, and dartAPIReady concurrently with initDartAPI
// under the race detector.
func TestDartAPIConcurrentPostAndInit(t *testing.T) {
	origInit := dartAPIInit.Swap(false)
	t.Cleanup(func() {
		dartAPIInit.Store(origInit)
	})

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_ = initDartAPI(nil)
				_ = dartAPIReady()
				_ = postDartString(42, "hello")
				_ = postDartBytes(42, []byte("bytes"))
				if !postDartBytes(42, nil) {
					t.Errorf("postDartBytes(empty) = false, want true")
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			dartAPIInit.Store(true)
			dartAPIInit.Store(false)
		}
	}()
	wg.Wait()
}

// TestSSHDartPortGuardsRejectBadPortAndUninitializedAPI verifies that
// tunn_ssh_connect, tunn_ssh_unix_http, tunn_ssh_pty_request, and
// tunn_ssh_sftp_transfer reject port == 0 and an uninitialized Dart Native API
// synchronously with {"error":...,"code":"invalid_request"}.
func TestSSHDartPortGuardsRejectBadPortAndUninitializedAPI(t *testing.T) {
	origInit := dartAPIInit.Swap(false)
	t.Cleanup(func() {
		dartAPIInit.Store(origInit)
	})

	got := decodeReply(t, sshConnectDart(`{"mode":"probe","target":"gpu.tunn"}`, 42, nil))
	if got["error"] != "ssh: dart api not initialized" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshConnectDart(uninitialized) = %v, want invalid_request", got)
	}
	got = decodeReply(t, sshUnixHTTPDart(1, `{"method":"GET","path":"/v1/status"}`, 42, nil))
	if got["error"] != "ssh unix http: dart api not initialized" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshUnixHTTPDart(uninitialized) = %v, want invalid_request", got)
	}
	got = decodeReply(t, sshPTYRequestDart(1, `{"name":"focus@tunn.sh"}`, 42, nil))
	if got["error"] != "ssh pty request: dart api not initialized" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshPTYRequestDart(uninitialized) = %v, want invalid_request", got)
	}

	dartAPIInit.Store(true)
	got = decodeReply(t, sshConnectDart(`{"mode":"probe","target":"gpu.tunn"}`, 0, nil))
	if got["error"] != "ssh: invalid port" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshConnectDart(port==0) = %v, want invalid_request", got)
	}
	got = decodeReply(t, sshUnixHTTPDart(1, `{"method":"GET","path":"/v1/status"}`, 0, nil))
	if got["error"] != "ssh unix http: invalid port" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshUnixHTTPDart(port==0) = %v, want invalid_request", got)
	}
	got = decodeReply(t, sshPTYRequestDart(1, `{"name":"focus@tunn.sh"}`, 0, nil))
	if got["error"] != "ssh pty request: invalid port" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshPTYRequestDart(port==0) = %v, want invalid_request", got)
	}
	got = decodeReply(t, sshSftpTransferDart(1, `{"op":"download_to_file","remote_path":"/a","local_path":"/b"}`, 0, nil))
	if got["error"] != "sftp transfer: invalid port" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshSftpTransferDart(port==0) = %v, want invalid_request", got)
	}
	dartAPIInit.Store(false)
	got = decodeReply(t, sshSftpTransferDart(1, `{"op":"download_to_file","remote_path":"/a","local_path":"/b"}`, 42, nil))
	if got["error"] != "sftp transfer: dart api not initialized" || got["code"] != sshErrInvalidRequest {
		t.Fatalf("sshSftpTransferDart(uninitialized) = %v, want invalid_request", got)
	}
}
