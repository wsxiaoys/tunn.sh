//go:build cgo

package main

import (
	"bytes"
	"testing"

	"tunn.sh/cmd/libtunn/internal/dartdltest"
)

// TestDartDLPostCapture installs a fake Dart Native API DL table through
// initDartAPI and verifies the exact Dart_CObject values, synchronous copy
// contract, short-circuits, and major-version gate of postDartString and
// postDartBytes.
func TestDartDLPostCapture(t *testing.T) {
	origInit := dartAPIInit.Swap(false)
	dartdltest.Reset()
	dartdltest.SetEnabled(true)
	t.Cleanup(func() {
		dartdltest.SetEnabled(false)
		dartdltest.Reset()
		dartAPIInit.Store(origInit)
	})

	layout := dartCObjectLayout()
	t.Logf("dartCObjectLayout: cobjectSize=%d valueSize=%d valueOffset=%d tdTypeOffset=%d tdLengthOffset=%d tdValuesOffset=%d",
		layout.cobjectSize, layout.valueSize, layout.valueOffset,
		layout.tdTypeOffset, layout.tdLengthOffset, layout.tdValuesOffset)

	const testPort int64 = 12345

	// Negative control: major = 1 must be rejected by the version gate and
	// leave postDartBytes returning false without invoking the capture.
	dartdltest.Reset()
	if err := initDartAPI(dartdltest.TableV1()); err == nil {
		t.Fatalf("initDartAPI(major=1) = nil, want version gate error")
	}
	if dartAPIReady() {
		t.Fatalf("dartAPIReady() = true after major=1 init failure, want false")
	}
	if ok := postDartBytes(testPort, []byte("blocked")); ok {
		t.Fatalf("postDartBytes after major=1 failure = true, want false")
	}
	if got := dartdltest.Snapshot(); got.Calls != 0 {
		t.Fatalf("capture calls after major=1 failure = %d, want 0", got.Calls)
	}

	// Install valid major = 2 fake Dart Native API DL table.
	if err := initDartAPI(dartdltest.TableV2()); err != nil {
		t.Fatalf("initDartAPI(major=2) error = %v, want nil", err)
	}
	if !dartAPIReady() {
		t.Fatalf("dartAPIReady() = false after major=2 init, want true")
	}

	// kString case: obj.type == 5 and value.as_string equals the posted message.
	dartdltest.Reset()
	const msg = `{"event":"status","state":"ready","route":"direct","rtt_ms":7,"link":"up"}`
	if ok := postDartString(testPort, msg); !ok {
		t.Fatalf("postDartString = false, want true")
	}
	strCap := dartdltest.Snapshot()
	t.Logf("observed kString: type=%d length=%d bytes=%d", strCap.ObjType, strCap.StrLen, len(strCap.Str))
	if strCap.Calls != 1 {
		t.Fatalf("kString capture calls = %d, want 1", strCap.Calls)
	}
	if strCap.PortID != testPort {
		t.Fatalf("kString port_id = %d, want %d", strCap.PortID, testPort)
	}
	if strCap.ObjType != 5 {
		t.Fatalf("kString obj.type = %d, want 5", strCap.ObjType)
	}
	if strCap.Str != msg {
		t.Fatalf("kString value.as_string = %q, want %q", strCap.Str, msg)
	}

	// kTypedData cases: short payload, payload > 64 KiB, and 0x00/0xFF payload.
	largePayload := make([]byte, 70*1024+13)
	for i := range largePayload {
		largePayload[i] = byte((i*31 + 17) & 0xff)
	}
	byteCases := []struct {
		name string
		data []byte
	}{
		{name: "short", data: []byte("SSH-2.0-tunn\r\n")},
		{name: "large_gt_64k", data: largePayload},
		{name: "null_and_ff", data: []byte{0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff, 0x00, 0xff}},
	}

	for _, tc := range byteCases {
		dartdltest.Reset()
		input := append([]byte(nil), tc.data...)
		if ok := postDartBytes(testPort, input); !ok {
			t.Fatalf("kTypedData[%s]: postDartBytes = false, want true", tc.name)
		}
		// Mutate the Go slice after return to confirm the callback copied the
		// bytes synchronously while postDartBytes was still on the stack.
		for i := range input {
			input[i] ^= 0xff
		}

		got := dartdltest.Snapshot()
		t.Logf("observed kTypedData[%s]: type=%d typed_data_type=%d length=%d bytes=%d",
			tc.name, got.ObjType, got.TDType, got.TDLength, len(got.Bytes))

		if got.Calls != 1 {
			t.Fatalf("kTypedData[%s]: capture calls = %d, want 1", tc.name, got.Calls)
		}
		if got.PortID != testPort {
			t.Fatalf("kTypedData[%s]: port_id = %d, want %d", tc.name, got.PortID, testPort)
		}
		if got.ObjType != 7 {
			t.Fatalf("kTypedData[%s]: obj.type = %d, want 7", tc.name, got.ObjType)
		}
		if got.TDType != 2 {
			t.Fatalf("kTypedData[%s]: as_typed_data.type = %d, want 2 (kUint8)", tc.name, got.TDType)
		}
		if got.TDLength != len(tc.data) {
			t.Fatalf("kTypedData[%s]: as_typed_data.length = %d, want %d", tc.name, got.TDLength, len(tc.data))
		}
		if len(got.Bytes) != len(tc.data) {
			t.Fatalf("kTypedData[%s]: copied byte count = %d, want %d", tc.name, len(got.Bytes), len(tc.data))
		}
		if !bytes.Equal(got.Bytes, tc.data) {
			t.Fatalf("kTypedData[%s]: captured bytes do not match input", tc.name)
		}
	}

	// Short circuits: empty/nil payload returns true without invoking capture.
	dartdltest.Reset()
	if ok := postDartBytes(testPort, nil); !ok {
		t.Fatalf("postDartBytes(nil) = false, want true")
	}
	if ok := postDartBytes(testPort, []byte{}); !ok {
		t.Fatalf("postDartBytes(empty) = false, want true")
	}
	if got := dartdltest.Snapshot(); got.Calls != 0 {
		t.Fatalf("capture calls for nil/empty payload = %d, want 0", got.Calls)
	}

	// Short circuit: port == 0 returns false without invoking capture.
	dartdltest.Reset()
	if ok := postDartBytes(0, []byte("ignored")); ok {
		t.Fatalf("postDartBytes(port=0) = true, want false")
	}
	if got := dartdltest.Snapshot(); got.Calls != 0 {
		t.Fatalf("capture calls for port=0 = %d, want 0", got.Calls)
	}

	// Short circuit: dartAPIInit == false returns false without invoking capture.
	dartAPIInit.Store(false)
	dartdltest.Reset()
	if ok := postDartBytes(testPort, []byte("uninitialized")); ok {
		t.Fatalf("postDartBytes(dartAPIInit=false) = true, want false")
	}
	if got := dartdltest.Snapshot(); got.Calls != 0 {
		t.Fatalf("capture calls for dartAPIInit=false = %d, want 0", got.Calls)
	}
}
