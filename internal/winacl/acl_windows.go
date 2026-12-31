//go:build windows

package winacl

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func wrapACLUnsupported(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case windows.ERROR_INVALID_FUNCTION,
			windows.ERROR_NOT_SUPPORTED,
			windows.ERROR_CALL_NOT_IMPLEMENTED:
			return fmt.Errorf("%w: %w", ErrACLUnsupported, err)
		}
	}
	return err
}

// ownerAllowedSIDs returns the deduplicated set of SIDs permitted full access
// on owner-only Windows files/sockets: the current token user, NT
// AUTHORITY\SYSTEM, and BUILTIN\Administrators (matching Win32-OpenSSH's
// private-key permission check).
func ownerAllowedSIDs() ([]*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("GetTokenUser: %w", err)
	}
	sysSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, fmt.Errorf("CreateWellKnownSid(SYSTEM): %w", err)
	}
	adminSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, fmt.Errorf("CreateWellKnownSid(Administrators): %w", err)
	}

	sids := []*windows.SID{tu.User.Sid}
	for _, extra := range []*windows.SID{sysSID, adminSID} {
		if !sidInSet(extra, sids) {
			sids = append(sids, extra)
		}
	}
	return sids, nil
}

func sidInSet(target *windows.SID, set []*windows.SID) bool {
	for _, s := range set {
		if s != nil && target.Equals(s) {
			return true
		}
	}
	return false
}

func restrictPathToOwner(path string, inheritance uint32) error {
	sids, err := ownerAllowedSIDs()
	if err != nil {
		return err
	}
	entries := make([]windows.EXPLICIT_ACCESS, 0, len(sids))
	for _, sid := range sids {
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("ACLFromEntries: %w", err)
	}
	err = windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	runtime.KeepAlive(dacl)
	if err != nil {
		return wrapACLUnsupported(err)
	}
	return nil
}

// RestrictFileToOwner applies a protected NTFS DACL on path granting
// GENERIC_ALL strictly to the current user, SYSTEM, and Administrators,
// stripping all inherited ACEs.
func RestrictFileToOwner(path string) error {
	return restrictPathToOwner(path, windows.NO_INHERITANCE)
}

// RestrictDirToOwner applies a protected inheritable NTFS DACL on directory
// path granting GENERIC_ALL strictly to the current user, SYSTEM, and
// Administrators for both the directory and newly created children.
func RestrictDirToOwner(path string) error {
	return restrictPathToOwner(path, windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT)
}

// VerifyOwnerOnly inspects path's NTFS DACL and returns an error if any
// non-inherit-only ACCESS_ALLOWED_ACE grants access to a SID outside
// {file owner, current user, SYSTEM, Administrators} (or if the DACL is NULL).
func VerifyOwnerOnly(path string) error {
	sd, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil {
		return wrapACLUnsupported(err)
	}
	defer runtime.KeepAlive(sd)

	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("%s: read DACL: %w", path, err)
	}
	allowed, err := ownerAllowedSIDs()
	if err != nil {
		return err
	}
	ownerSID, _, _ := sd.Owner()
	return verifyDACL(path, dacl, ownerSID, allowed)
}

func verifyDACL(path string, dacl *windows.ACL, ownerSID *windows.SID, allowed []*windows.SID) error {
	if dacl == nil {
		return fmt.Errorf("%s: Windows NTFS permissions are too open (NULL DACL allows Everyone); restrict NTFS ACLs to owner-only", path)
	}
	if ownerSID != nil && !sidInSet(ownerSID, allowed) {
		allowed = append(append([]*windows.SID(nil), allowed...), ownerSID)
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return fmt.Errorf("%s: GetAce(%d): %w", path, i, err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.IsValid() {
			continue
		}
		if !sidInSet(sid, allowed) {
			return fmt.Errorf("%s: Windows NTFS permissions are too open (accessible by %s); restrict NTFS ACLs to owner-only", path, sid.String())
		}
	}
	return nil
}
