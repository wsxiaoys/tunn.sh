//go:build cgo

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

var dartSDKRequiredHeaders = []string{
	"dart_api_dl.h",
	"dart_native_api.h",
	"dart_version.h",
}

// findDartSDKIncludeDir locates the Dart SDK C header directory without
// hardcoding a host-specific path. Search order:
//  1. $TUNN_DART_SDK_INCLUDE (if set)
//  2. $FLUTTER_ROOT/bin/cache/dart-sdk/include (if $FLUTTER_ROOT is set)
//  3. the `flutter` executable on PATH, resolved to its SDK root + /bin/cache/dart-sdk/include
func findDartSDKIncludeDir() (string, []string) {
	var candidates []string
	if v := strings.TrimSpace(os.Getenv("TUNN_DART_SDK_INCLUDE")); v != "" {
		candidates = append(candidates, v)
	}
	if v := strings.TrimSpace(os.Getenv("FLUTTER_ROOT")); v != "" {
		candidates = append(candidates, filepath.Join(v, "bin", "cache", "dart-sdk", "include"))
	}
	if flutterBin, err := exec.LookPath("flutter"); err == nil {
		if resolved, err := filepath.EvalSymlinks(flutterBin); err == nil {
			flutterBin = resolved
		}
		flutterRoot := filepath.Dir(filepath.Dir(flutterBin))
		candidates = append(candidates, filepath.Join(flutterRoot, "bin", "cache", "dart-sdk", "include"))
	}

	var tried []string
	seen := make(map[string]bool, len(candidates))
	for _, dir := range candidates {
		cleaned := filepath.Clean(dir)
		if seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		tried = append(tried, cleaned)
		if hasDartSDKHeaders(cleaned) {
			if abs, err := filepath.Abs(cleaned); err == nil {
				return abs, tried
			}
			return cleaned, tried
		}
	}
	return "", tried
}

func hasDartSDKHeaders(dir string) bool {
	for _, name := range dartSDKRequiredHeaders {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func findCCompiler() (string, []string) {
	var candidates []string
	if cc := strings.TrimSpace(os.Getenv("CC")); cc != "" {
		candidates = append(candidates, cc)
	}
	candidates = append(candidates, "cc", "gcc", "clang")

	var tried []string
	seen := make(map[string]bool, len(candidates))
	for _, name := range candidates {
		if seen[name] {
			continue
		}
		seen[name] = true
		tried = append(tried, name)
		if path, err := exec.LookPath(name); err == nil {
			return path, tried
		}
	}
	return "", tried
}

// TestDartDLABIAgainstSDKHeaders compiles a standalone C probe against the real
// Dart SDK headers and verifies that the hand-written subset in dart_dl.go
// matches the SDK's major version, enum values, struct sizes, and field offsets.
func TestDartDLABIAgainstSDKHeaders(t *testing.T) {
	t.Parallel()

	skipOrFatal := t.Skipf
	if os.Getenv("TUNN_REQUIRE_DART_ABI_CHECK") == "1" {
		skipOrFatal = t.Fatalf
	}

	if unsafe.Sizeof(uintptr(0)) != 8 {
		skipOrFatal("Dart DL ABI drift check only targets 64-bit platforms (uintptr=%d bytes)", unsafe.Sizeof(uintptr(0)))
	}

	includeDir, triedDirs := findDartSDKIncludeDir()
	if includeDir == "" {
		if len(triedDirs) == 0 {
			skipOrFatal("dart_api_dl.h not found; tried none (TUNN_DART_SDK_INCLUDE unset, FLUTTER_ROOT unset, flutter not on PATH); set TUNN_DART_SDK_INCLUDE or FLUTTER_ROOT")
		}
		skipOrFatal("dart_api_dl.h not found; tried %s; set TUNN_DART_SDK_INCLUDE or FLUTTER_ROOT", strings.Join(triedDirs, ", "))
	}

	cc, triedCC := findCCompiler()
	if cc == "" {
		skipOrFatal("no C compiler found; tried %s; cannot compile Dart SDK ABI probe", strings.Join(triedCC, ", "))
	}

	apiDLHeader := filepath.Join(includeDir, "dart_api_dl.h")
	versionHeader := filepath.Join(includeDir, "dart_version.h")

	probeSrc := fmt.Sprintf(`#include <stddef.h>
#include <stdio.h>
#include %q
#include %q

int main(void) {
	printf("DART_API_DL_MAJOR_VERSION=%%d\n", (int)DART_API_DL_MAJOR_VERSION);
	printf("Dart_CObject_kString=%%d\n", (int)Dart_CObject_kString);
	printf("Dart_CObject_kTypedData=%%d\n", (int)Dart_CObject_kTypedData);
	printf("Dart_TypedData_kUint8=%%d\n", (int)Dart_TypedData_kUint8);
	printf("sizeof(Dart_CObject)=%%zu\n", sizeof(Dart_CObject));
	printf("sizeof(Dart_CObject.value)=%%zu\n", sizeof(((Dart_CObject*)0)->value));
	printf("offsetof(Dart_CObject,value)=%%zu\n", offsetof(Dart_CObject, value));
	printf("offsetof(Dart_CObject,value.as_typed_data.type)=%%zu\n", offsetof(Dart_CObject, value.as_typed_data.type));
	printf("offsetof(Dart_CObject,value.as_typed_data.length)=%%zu\n", offsetof(Dart_CObject, value.as_typed_data.length));
	printf("offsetof(Dart_CObject,value.as_typed_data.values)=%%zu\n", offsetof(Dart_CObject, value.as_typed_data.values));
	return 0;
}
`, apiDLHeader, versionHeader)

	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "dart_dl_abi_probe.c")
	binPath := filepath.Join(tmpDir, "dart_dl_abi_probe")
	if err := os.WriteFile(srcPath, []byte(probeSrc), 0o600); err != nil {
		t.Fatalf("write ABI probe source: %v", err)
	}

	compileOut, err := exec.Command(cc, "-o", binPath, srcPath).CombinedOutput()
	if err != nil {
		t.Fatalf("compile Dart SDK ABI probe with %s: %v\n%s", cc, err, string(compileOut))
	}

	runOut, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("run Dart SDK ABI probe: %v\n%s", err, string(runOut))
	}

	sdk := make(map[string]int)
	for _, line := range strings.Split(strings.TrimSpace(string(runOut)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("unexpected probe output line %q (full output:\n%s)", line, string(runOut))
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			t.Fatalf("parse probe value %q=%q: %v", k, v, err)
		}
		sdk[strings.TrimSpace(k)] = n
	}

	consts := dartDLConsts()
	layout := dartCObjectLayout()

	exactChecks := []struct {
		field     string
		handName  string
		handValue int
		sdkKey    string
	}{
		{"DART_API_DL_MAJOR_VERSION", "TUNN_DART_API_DL_MAJOR_VERSION", consts.apiDLMajorVersion, "DART_API_DL_MAJOR_VERSION"},
		{"Dart_CObject_kString", "TUNN_DART_COBJECT_KSTRING", consts.cobjectKString, "Dart_CObject_kString"},
		{"Dart_CObject_kTypedData", "TUNN_DART_COBJECT_KTYPEDDATA", consts.cobjectKTypedData, "Dart_CObject_kTypedData"},
		{"Dart_TypedData_kUint8", "TUNN_DART_TYPED_DATA_KUINT8", consts.typedDataKUint8, "Dart_TypedData_kUint8"},
		{"offsetof(Dart_CObject, value)", "offsetof(tunn_dart_cobject_t, value)", layout.valueOffset, "offsetof(Dart_CObject,value)"},
		{"offsetof(Dart_CObject, value.as_typed_data.type)", "offsetof(tunn_dart_cobject_t, value.as_typed_data.type)", layout.tdTypeOffset, "offsetof(Dart_CObject,value.as_typed_data.type)"},
		{"offsetof(Dart_CObject, value.as_typed_data.length)", "offsetof(tunn_dart_cobject_t, value.as_typed_data.length)", layout.tdLengthOffset, "offsetof(Dart_CObject,value.as_typed_data.length)"},
		{"offsetof(Dart_CObject, value.as_typed_data.values)", "offsetof(tunn_dart_cobject_t, value.as_typed_data.values)", layout.tdValuesOffset, "offsetof(Dart_CObject,value.as_typed_data.values)"},
	}

	for _, tc := range exactChecks {
		sdkVal, ok := sdk[tc.sdkKey]
		if !ok {
			t.Fatalf("missing probe key %q in output:\n%s", tc.sdkKey, string(runOut))
		}
		if tc.handValue != sdkVal {
			t.Errorf("ABI drift on %s: dart_dl.go (%s) = %d, Dart SDK (%s) = %d",
				tc.field, tc.handName, tc.handValue, includeDir, sdkVal)
		}
	}

	// tunn_dart_cobject_t is always zero-initialized on the stack and passed by
	// pointer to Dart_PostCObject; its union includes extra padding (_pad[6]), so
	// its size must be >= the SDK's size rather than strictly equal.
	minSizeChecks := []struct {
		field     string
		handName  string
		handValue int
		sdkKey    string
	}{
		{"sizeof(Dart_CObject)", "sizeof(tunn_dart_cobject_t)", layout.cobjectSize, "sizeof(Dart_CObject)"},
		{"sizeof(Dart_CObject.value)", "sizeof(tunn_dart_cobject_t.value)", layout.valueSize, "sizeof(Dart_CObject.value)"},
	}

	for _, tc := range minSizeChecks {
		sdkVal, ok := sdk[tc.sdkKey]
		if !ok {
			t.Fatalf("missing probe key %q in output:\n%s", tc.sdkKey, string(runOut))
		}
		if tc.handValue < sdkVal {
			t.Errorf("ABI drift on %s: dart_dl.go (%s) = %d < Dart SDK (%s) = %d",
				tc.field, tc.handName, tc.handValue, includeDir, sdkVal)
		}
	}
}
