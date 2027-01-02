//go:build windows

package ext

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// SecureSocketDir applies a protected NTFS DACL granting access exclusively to
// the current process user SID (and inheritable by child files).
func SecureSocketDir(dir string) error {
	return setCurrentUserOnlyDACL(dir, windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT)
}

// SecureSocketFile applies a protected NTFS DACL granting access exclusively to
// the current process user SID on the socket file.
func SecureSocketFile(path string) error {
	return setCurrentUserOnlyDACL(path, windows.NO_INHERITANCE)
}

func setCurrentUserOnlyDACL(path string, inheritance uint32) error {
	tok := windows.GetCurrentProcessToken()
	user, err := tok.GetTokenUser()
	if err != nil {
		return fmt.Errorf("ext: get current process token user: %w", err)
	}
	ea := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
			},
		},
	}
	acl, err := windows.ACLFromEntries(ea, nil)
	if err != nil {
		return fmt.Errorf("ext: build user-only DACL: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		acl,
		nil,
	); err != nil {
		return fmt.Errorf("ext: set user-only DACL on %s: %w", path, err)
	}
	return nil
}
