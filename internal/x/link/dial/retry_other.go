//go:build !windows

package dial

func isOSTransientDialErr(error) bool { return false }
