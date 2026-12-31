//go:build !windows

package main

import "os/exec"

func detachUpConsole()         {}
func bindForegroundJobObject() {}

func startDetachedBrowser(build func() *exec.Cmd) error {
	return build().Start()
}
