// Command libtunn builds the embedded `tunn dial` library the Flutter macOS
// app links: `go build -buildmode=c-shared` produces libtunn.dylib (and
// libtunn.h) exposing the C API in export.go. Dart reaches it through dart:ffi
// with no MethodChannel.
//
// The no-op main lets `go build ./...` (CGO_ENABLED=0, the server image) type-
// check this package: without cgo the //export file is excluded and only this
// stub remains.
package main

//go:generate go run gen_exports.go

func main() {}
