//go:build !ios

package main

func platformTUNProfile() tunProfile {
	return defaultTUNProfile()
}
