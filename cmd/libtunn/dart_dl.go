//go:build cgo

package main

/*
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

// Minimal ABI-compatible subset of the Dart SDK's dart_api_dl.h / dart_native_api.h
// (major version 2, stable since Dart 2.9), so cmd/libtunn builds without
// needing Dart SDK C headers installed on the host.

#define TUNN_DART_API_DL_MAJOR_VERSION 2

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

// Enum values from dart_native_api.h / dart_api.h:
//   Dart_CObject_kString    = 5
//   Dart_CObject_kTypedData = 7
//   Dart_TypedData_kUint8   = 2
enum {
	TUNN_DART_COBJECT_KSTRING    = 5,
	TUNN_DART_COBJECT_KTYPEDDATA = 7,
	TUNN_DART_TYPED_DATA_KUINT8  = 2,
};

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

typedef bool (*tunn_dart_post_cobject_fn)(tunn_dart_port_t port_id, tunn_dart_cobject_t* message);

static tunn_dart_post_cobject_fn tunn_dart_post_cobject = NULL;

static int tunn_dart_init_api_dl(void* data) {
	if (data == NULL) {
		return -1;
	}
	const tunn_dart_api_t* api = (const tunn_dart_api_t*)data;
	if (api->major != TUNN_DART_API_DL_MAJOR_VERSION || api->functions == NULL) {
		return -2;
	}
	const tunn_dart_api_entry_t* entry = api->functions;
	while (entry->name != NULL) {
		if (strcmp(entry->name, "Dart_PostCObject") == 0) {
			if (entry->function == NULL) {
				return -3;
			}
			tunn_dart_post_cobject = (tunn_dart_post_cobject_fn)entry->function;
			return 0;
		}
		entry++;
	}
	return -3;
}

static int tunn_dart_api_dl_major_version(void) {
	return TUNN_DART_API_DL_MAJOR_VERSION;
}

static int tunn_dart_cobject_kstring(void) {
	return TUNN_DART_COBJECT_KSTRING;
}

static int tunn_dart_cobject_ktypeddata(void) {
	return TUNN_DART_COBJECT_KTYPEDDATA;
}

static int tunn_dart_typed_data_kuint8(void) {
	return TUNN_DART_TYPED_DATA_KUINT8;
}

static size_t tunn_dart_cobject_size(void) {
	return sizeof(tunn_dart_cobject_t);
}

static size_t tunn_dart_cobject_value_size(void) {
	return sizeof(((tunn_dart_cobject_t*)0)->value);
}

static size_t tunn_dart_cobject_value_offset(void) {
	return offsetof(tunn_dart_cobject_t, value);
}

static size_t tunn_dart_typed_data_type_offset(void) {
	return offsetof(tunn_dart_cobject_t, value.as_typed_data.type);
}

static size_t tunn_dart_typed_data_length_offset(void) {
	return offsetof(tunn_dart_cobject_t, value.as_typed_data.length);
}

static size_t tunn_dart_typed_data_values_offset(void) {
	return offsetof(tunn_dart_cobject_t, value.as_typed_data.values);
}

static bool tunn_dart_post_string(int64_t port_id, const char* msg) {
	if (tunn_dart_post_cobject == NULL || port_id == 0) {
		return false;
	}
	tunn_dart_cobject_t obj;
	memset(&obj, 0, sizeof(obj));
	obj.type = TUNN_DART_COBJECT_KSTRING;
	obj.value.as_string = msg;
	return tunn_dart_post_cobject((tunn_dart_port_t)port_id, &obj);
}

static bool tunn_dart_post_bytes(int64_t port_id, const uint8_t* data, intptr_t length) {
	if (tunn_dart_post_cobject == NULL || port_id == 0 || data == NULL || length <= 0) {
		return false;
	}
	tunn_dart_cobject_t obj;
	memset(&obj, 0, sizeof(obj));
	obj.type = TUNN_DART_COBJECT_KTYPEDDATA;
	obj.value.as_typed_data.type = TUNN_DART_TYPED_DATA_KUINT8;
	obj.value.as_typed_data.length = length;
	obj.value.as_typed_data.values = data;
	return tunn_dart_post_cobject((tunn_dart_port_t)port_id, &obj);
}
*/
import "C"

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

var (
	dartAPIMu   sync.Mutex
	dartAPIInit atomic.Bool
)

// initDartAPI initializes the Dart Native API DL function pointer once.
func initDartAPI(data unsafe.Pointer) error {
	if dartAPIInit.Load() {
		return nil
	}
	dartAPIMu.Lock()
	defer dartAPIMu.Unlock()
	if dartAPIInit.Load() {
		return nil
	}
	if rc := C.tunn_dart_init_api_dl(data); rc != 0 {
		return fmt.Errorf("dart api dl init failed (%d)", int(rc))
	}
	dartAPIInit.Store(true)
	return nil
}

type dartDLConstants struct {
	apiDLMajorVersion int
	cobjectKString    int
	cobjectKTypedData int
	typedDataKUint8   int
}

// dartDLConsts returns the hand-written Dart DL version and enum constants for ABI tests.
func dartDLConsts() dartDLConstants {
	return dartDLConstants{
		apiDLMajorVersion: int(C.tunn_dart_api_dl_major_version()),
		cobjectKString:    int(C.tunn_dart_cobject_kstring()),
		cobjectKTypedData: int(C.tunn_dart_cobject_ktypeddata()),
		typedDataKUint8:   int(C.tunn_dart_typed_data_kuint8()),
	}
}

type dartCObjectABI struct {
	cobjectSize    int
	valueSize      int
	valueOffset    int
	tdTypeOffset   int
	tdLengthOffset int
	tdValuesOffset int
}

// dartCObjectLayout returns sizes and field offsets of tunn_dart_cobject_t for ABI tests.
func dartCObjectLayout() dartCObjectABI {
	return dartCObjectABI{
		cobjectSize:    int(C.tunn_dart_cobject_size()),
		valueSize:      int(C.tunn_dart_cobject_value_size()),
		valueOffset:    int(C.tunn_dart_cobject_value_offset()),
		tdTypeOffset:   int(C.tunn_dart_typed_data_type_offset()),
		tdLengthOffset: int(C.tunn_dart_typed_data_length_offset()),
		tdValuesOffset: int(C.tunn_dart_typed_data_values_offset()),
	}
}

// dartAPIReady reports whether initDartAPI has succeeded.
func dartAPIReady() bool {
	return dartAPIInit.Load()
}

// ensureDartPort validates port and lazily initializes the Dart Native API DL
// bridge when dartAPI is provided.
func ensureDartPort(op string, port int64, dartAPI unsafe.Pointer) error {
	if port == 0 {
		return fmt.Errorf("%s: invalid port", op)
	}
	if dartAPI != nil {
		return initDartAPI(dartAPI)
	}
	if !dartAPIReady() {
		return fmt.Errorf("%s: dart api not initialized", op)
	}
	return nil
}

// roomWatchStartDart is the testable Go implementation behind tunn_room_watch_start.
func roomWatchStartDart(relay, keyPEM, hostKeyLine string, port int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("room watch", port, dartAPI); err != nil {
		return errorJSON(err)
	}
	return roomWatchStart(relay, keyPEM, hostKeyLine, func(line string) bool {
		return postDartString(port, line)
	})
}

// pairStartDart is the testable Go implementation behind tunn_pair_start.
func pairStartDart(rawLink, keyPEM, label string, port int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("pair", port, dartAPI); err != nil {
		return errorJSON(err)
	}
	return pairStart(rawLink, keyPEM, label, func(line string) bool {
		return postDartString(port, line)
	})
}

// sshConnectDart is the testable Go implementation behind tunn_ssh_connect.
func sshConnectDart(reqJSON string, dartPort int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("ssh", dartPort, dartAPI); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, err)
	}
	return sshConnect(
		reqJSON,
		func(chunk []byte) bool { return postDartBytes(dartPort, chunk) },
		func(msg string) bool { return postDartString(dartPort, msg) },
	)
}

// sshCtrlOpenDart is the testable Go implementation behind tunn_ssh_ctrl_open.
func sshCtrlOpenDart(id uint64, dartPort int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("ssh ctrl", dartPort, dartAPI); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, err)
	}
	return sshCtrlOpen(
		id,
		func(chunk []byte) bool { return postDartBytes(dartPort, chunk) },
		func(msg string) bool { return postDartString(dartPort, msg) },
	)
}

// sshUnixHTTPDart is the testable Go implementation behind tunn_ssh_unix_http.
func sshUnixHTTPDart(id uint64, reqJSON string, dartPort int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("ssh unix http", dartPort, dartAPI); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, err)
	}
	return sshUnixHTTP(id, reqJSON, func(msg string) bool {
		return postDartString(dartPort, msg)
	})
}

// sshPTYRequestDart is the testable Go implementation behind tunn_ssh_pty_request.
func sshPTYRequestDart(id uint64, reqJSON string, dartPort int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("ssh pty request", dartPort, dartAPI); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, err)
	}
	return sshPTYRequest(id, reqJSON, func(msg string) bool {
		return postDartString(dartPort, msg)
	})
}

// sshSftpTransferDart is the testable Go implementation behind
// tunn_ssh_sftp_transfer.
func sshSftpTransferDart(sftpID uint64, reqJSON string, dartPort int64, dartAPI unsafe.Pointer) string {
	if err := ensureDartPort("sftp transfer", dartPort, dartAPI); err != nil {
		return sshSftpErrorJSON(sshErrInvalidRequest, err)
	}
	return sshSftpTransfer(sftpID, reqJSON, func(msg string) bool {
		return postDartString(dartPort, msg)
	})
}

// postDartString posts msg as a Dart_CObject string to the given Dart SendPort.
// Dart_PostCObject copies the string synchronously before returning.
func postDartString(port int64, msg string) bool {
	if !dartAPIInit.Load() || port == 0 {
		return false
	}
	cMsg := C.CString(msg)
	defer C.free(unsafe.Pointer(cMsg))
	return bool(C.tunn_dart_post_string(C.int64_t(port), cMsg))
}

// postDartBytes posts data as a Dart_CObject Uint8List to the given Dart
// SendPort. Dart_PostCObject copies the buffer synchronously before returning,
// so the caller's slice is not retained and does not need a C heap copy.
func postDartBytes(port int64, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	if !dartAPIInit.Load() || port == 0 {
		return false
	}
	ok := bool(C.tunn_dart_post_bytes(C.int64_t(port), (*C.uint8_t)(unsafe.Pointer(&data[0])), C.intptr_t(len(data))))
	runtime.KeepAlive(data)
	return ok
}
