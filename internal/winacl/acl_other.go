//go:build !windows

package winacl

// RestrictFileToOwner is a no-op on non-Windows platforms (where POSIX mode
// bits enforced via os.Chmod govern access).
func RestrictFileToOwner(string) error { return nil }

// RestrictDirToOwner is a no-op on non-Windows platforms.
func RestrictDirToOwner(string) error { return nil }

// VerifyOwnerOnly is a no-op on non-Windows platforms.
func VerifyOwnerOnly(string) error { return nil }
