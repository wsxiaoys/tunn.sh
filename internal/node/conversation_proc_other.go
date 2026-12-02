//go:build !linux

package node

const isLinux = false

// snapshotProc is never reached on a non-Linux host (snapshotProcs asks ps
// instead); it exists so the package builds on every platform.
func snapshotProc() []procInfo { return nil }
