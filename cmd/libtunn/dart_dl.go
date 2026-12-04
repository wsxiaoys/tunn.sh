//go:build cgo

package main

/*
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

// Minimal ABI-compatible subset of the Dart SDK's dart_api_dl.h / dart_native_api.h
// (major version 2, stable since Dart 2.9), so cmd/libtunn builds without
// needing Dart SDK C headers installed on the host.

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

// Dart_CObject_kString = 5 in dart_native_api.h.
enum {
	TUNN_DART_COBJECT_KSTRING = 5,
};

typedef struct {
	int32_t type;
	union {
		bool as_bool;
		int32_t as_int32;
		int64_t as_int64;
		double as_double;
		const char* as_string;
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
	if (api->major != 2 || api->functions == NULL) {
		return -2;
	}
	const tunn_dart_api_entry_t* entry = api->functions;
	while (entry->name != NULL) {
		if (strcmp(entry->name, "Dart_PostCObject") == 0) {
			tunn_dart_post_cobject = (tunn_dart_post_cobject_fn)entry->function;
			return 0;
		}
		entry++;
	}
	return -3;
}

static size_t tunn_dart_cobject_value_size(void) {
	return sizeof(((tunn_dart_cobject_t*)0)->value);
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
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

var (
	dartAPIMu   sync.Mutex
	dartAPIInit bool
)

// initDartAPI initializes the Dart Native API DL function pointer once.
func initDartAPI(data unsafe.Pointer) error {
	dartAPIMu.Lock()
	defer dartAPIMu.Unlock()
	if dartAPIInit {
		return nil
	}
	if rc := C.tunn_dart_init_api_dl(data); rc != 0 {
		return fmt.Errorf("dart api dl init failed (%d)", int(rc))
	}
	dartAPIInit = true
	return nil
}

// dartCObjectValueSize returns sizeof(tunn_dart_cobject_t.value) for tests.
func dartCObjectValueSize() int {
	return int(C.tunn_dart_cobject_value_size())
}

// dartAPIReady reports whether initDartAPI has succeeded.
func dartAPIReady() bool {
	dartAPIMu.Lock()
	defer dartAPIMu.Unlock()
	return dartAPIInit
}

// roomWatchStartDart is the testable Go implementation behind tunn_room_watch_start.
func roomWatchStartDart(relay, user, keyPEM, hostKeyLine string, port int64, dartAPI unsafe.Pointer) string {
	if port == 0 {
		return errorJSON(errors.New("room watch: invalid port"))
	}
	if dartAPI != nil {
		if err := initDartAPI(dartAPI); err != nil {
			return errorJSON(err)
		}
	} else if !dartAPIReady() {
		return errorJSON(errors.New("room watch: dart api not initialized"))
	}
	return roomWatchStart(relay, user, keyPEM, hostKeyLine, func(line string) bool {
		return postDartString(port, line)
	})
}

// postDartString posts msg as a Dart_CObject string to the given Dart SendPort.
// Dart_PostCObject copies the string synchronously before returning.
func postDartString(port int64, msg string) bool {
	dartAPIMu.Lock()
	ready := dartAPIInit
	dartAPIMu.Unlock()
	if !ready || port == 0 {
		return false
	}
	cMsg := C.CString(msg)
	defer C.free(unsafe.Pointer(cMsg))
	return bool(C.tunn_dart_post_string(C.int64_t(port), cMsg))
}
