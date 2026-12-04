//go:build !linux

package node

const isLinux = false

// snapshotProc is never reached on a non-Linux host (snapshotProcs asks ps
// instead); it exists so the package builds on every platform.
func snapshotProc() []procInfo { return nil }

// procStart and procOpenFiles are Linux /proc helpers; non-Linux hosts use ps
// and lsof instead.
func procStart(int) int64        { return 0 }
func procOpenFiles(int) []string { return nil }
