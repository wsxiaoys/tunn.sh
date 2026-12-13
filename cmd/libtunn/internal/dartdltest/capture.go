//go:build cgo

// Package dartdltest provides a fake Dart Native API DL table and synchronous
// Dart_PostCObject capture callback for cmd/libtunn tests. Go forbids
// `import "C"` directly inside *_test.go files, so the C capture preamble lives
// in this test-only internal helper package (never imported by production code).
package dartdltest

/*
#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef int64_t tunn_dart_port_t;

typedef struct {
	const char* name;
	void (*function)(void);
} tunn_dart_api_entry_t;

typedef struct {
	const int major;
	const int minor;
	const tunn_dart_api_entry_t* const functions;
} tunn_dart_api_t;

typedef struct {
	int32_t type;
	union {
		bool as_bool;
		int32_t as_int32;
		int64_t as_int64;
		double as_double;
		const char* as_string;
		struct {
			int32_t type;
			intptr_t length;
			const uint8_t* values;
		} as_typed_data;
		uint64_t _pad[6];
	} value;
} tunn_dart_cobject_t;

typedef struct {
	int calls;
	tunn_dart_port_t port_id;
	int32_t obj_type;
	int32_t td_type;
	intptr_t td_length;
	uint8_t* bytes;
	size_t bytes_len;
	char* str;
	size_t str_len;
} test_dart_capture_t;

static atomic_int test_capture_enabled = 0;
static test_dart_capture_t test_capture;

static void test_capture_set_enabled(int enabled) {
	atomic_store(&test_capture_enabled, enabled);
}

static void test_capture_reset(void) {
	free(test_capture.bytes);
	free(test_capture.str);
	memset(&test_capture, 0, sizeof(test_capture));
}

static bool test_capture_post_cobject(tunn_dart_port_t port_id, tunn_dart_cobject_t* obj) {
	if (!atomic_load(&test_capture_enabled)) {
		return false;
	}
	free(test_capture.bytes);
	free(test_capture.str);
	test_capture.bytes = NULL;
	test_capture.bytes_len = 0;
	test_capture.str = NULL;
	test_capture.str_len = 0;

	test_capture.calls++;
	test_capture.port_id = port_id;
	if (obj == NULL) {
		return false;
	}
	test_capture.obj_type = obj->type;
	if (obj->type == 5 && obj->value.as_string != NULL) {
		size_t n = strlen(obj->value.as_string);
		test_capture.str = (char*)malloc(n + 1);
		if (test_capture.str == NULL) {
			return false;
		}
		memcpy(test_capture.str, obj->value.as_string, n + 1);
		test_capture.str_len = n;
	} else if (obj->type == 7) {
		test_capture.td_type = obj->value.as_typed_data.type;
		test_capture.td_length = obj->value.as_typed_data.length;
		if (obj->value.as_typed_data.values != NULL && obj->value.as_typed_data.length > 0) {
			size_t n = (size_t)obj->value.as_typed_data.length;
			test_capture.bytes = (uint8_t*)malloc(n);
			if (test_capture.bytes == NULL) {
				return false;
			}
			memcpy(test_capture.bytes, obj->value.as_typed_data.values, n);
			test_capture.bytes_len = n;
		}
	}
	return true;
}

static const tunn_dart_api_entry_t test_dart_api_entries[] = {
	{ "Dart_PostCObject", (void (*)(void))test_capture_post_cobject },
	{ NULL, NULL },
};

static const tunn_dart_api_t test_dart_api_v2 = {
	2,
	0,
	test_dart_api_entries,
};

static const tunn_dart_api_t test_dart_api_v1 = {
	1,
	0,
	test_dart_api_entries,
};

static const test_dart_capture_t* test_capture_get(void) {
	return &test_capture;
}

static void* test_dart_api_table_v2(void) {
	return (void*)&test_dart_api_v2;
}

static void* test_dart_api_table_v1(void) {
	return (void*)&test_dart_api_v1;
}
*/
import "C"

import "unsafe"

// Capture holds the fields observed synchronously inside the fake
// Dart_PostCObject callback during the most recent call.
type Capture struct {
	Calls    int
	PortID   int64
	ObjType  int32
	TDType   int32
	TDLength int
	Bytes    []byte
	Str      string
	StrLen   int
}

// TableV2 returns a pointer to the fake Dart Native API DL table with major = 2.
func TableV2() unsafe.Pointer {
	return C.test_dart_api_table_v2()
}

// TableV1 returns a pointer to the same fake Dart Native API DL entry table
// wrapped with major = 1 to exercise the version gate.
func TableV1() unsafe.Pointer {
	return C.test_dart_api_table_v1()
}

// SetEnabled controls whether the fake Dart_PostCObject callback records calls.
func SetEnabled(enabled bool) {
	if enabled {
		C.test_capture_set_enabled(1)
		return
	}
	C.test_capture_set_enabled(0)
}

// Reset clears the captured state and frees any copied C buffers.
func Reset() {
	C.test_capture_reset()
}

// Snapshot returns a Go copy of the most recently captured Dart_PostCObject call.
func Snapshot() Capture {
	cap := C.test_capture_get()
	out := Capture{
		Calls:    int(cap.calls),
		PortID:   int64(cap.port_id),
		ObjType:  int32(cap.obj_type),
		TDType:   int32(cap.td_type),
		TDLength: int(cap.td_length),
		StrLen:   int(cap.str_len),
	}
	if cap.str != nil {
		out.Str = C.GoStringN(cap.str, C.int(cap.str_len))
	}
	if cap.bytes != nil && cap.bytes_len > 0 {
		out.Bytes = C.GoBytes(unsafe.Pointer(cap.bytes), C.int(cap.bytes_len))
	}
	return out
}
