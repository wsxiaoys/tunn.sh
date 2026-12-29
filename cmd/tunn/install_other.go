//go:build !windows

package main

func inWindowsUserPath(string) bool { return false }
