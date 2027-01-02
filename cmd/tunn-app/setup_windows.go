//go:build !unix

package main

func loginShellName() string { return "PowerShell" }

func chooseMuxerInteractive(_ string, _ func(string) (string, error)) (command string, ok bool, err error) {
	return "", false, nil
}
