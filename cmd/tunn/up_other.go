//go:build !windows

package main

func detachUpConsole()         {}
func bindForegroundJobObject() {}
