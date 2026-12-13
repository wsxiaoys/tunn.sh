//go:build tunn_dart_selftest && cgo

package main

/*
#include <stdint.h>
*/
import "C"

import "unsafe"

// Test-only Dart DL byte-path seam. This file is guarded by the
// tunn_dart_selftest build tag and is never compiled into shipped builds.
//
// tunn_dart_selftest_post_bytes initializes the Dart Native API DL pointer
// (idempotently) and forwards a copy of data[0:length] through the production
// postDartBytes helper to the given Dart SendPort. Returns 1 on success and 0
// on failure.
//
//export tunn_dart_selftest_post_bytes
func tunn_dart_selftest_post_bytes(dartAPI unsafe.Pointer, port C.int64_t, data *C.uint8_t, length C.intptr_t) C.int {
	if length < 0 {
		return 0
	}
	if err := initDartAPI(dartAPI); err != nil {
		return 0
	}
	var buf []byte
	if length > 0 {
		if data == nil {
			return 0
		}
		buf = make([]byte, int(length))
		copy(buf, unsafe.Slice((*byte)(unsafe.Pointer(data)), int(length)))
	}
	if !postDartBytes(int64(port), buf) {
		return 0
	}
	return 1
}
