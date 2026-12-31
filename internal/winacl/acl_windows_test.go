//go:build windows

package winacl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// grantBuiltinUsersInherited grants BUILTIN\Users (S-1-5-32-545) inheritable
// read+execute access on dir, simulating a shared parent directory such as
// C:\Temp or C:\ProgramData.
func grantBuiltinUsersInherited(t *testing.T, dir string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", dir, err)
	}
	existing, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("sd.DACL: %v", err)
	}
	usersSID, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(Users): %v", err)
	}
	dacl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_READ | windows.GENERIC_EXECUTE,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(usersSID),
		},
	}}, existing)
	if err != nil {
		t.Fatalf("ACLFromEntries: %v", err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatalf("SetNamedSecurityInfo(%s): %v", dir, err)
	}
}

func TestVerifyDACL(t *testing.T) {
	t.Parallel()
	allowed, err := ownerAllowedSIDs()
	if err != nil {
		t.Fatalf("ownerAllowedSIDs: %v", err)
	}
	usersSID, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(Users): %v", err)
	}
	worldSID, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(World): %v", err)
	}

	// NULL DACL must be rejected.
	if err := verifyDACL("secret", nil, nil, allowed); err == nil || !strings.Contains(err.Error(), "NULL DACL") {
		t.Fatalf("verifyDACL(nil) = %v, want NULL DACL error", err)
	}

	// Owner-only DACL (self + SYSTEM + Administrators) must pass.
	var okEntries []windows.EXPLICIT_ACCESS
	for _, sid := range allowed {
		okEntries = append(okEntries, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.NO_INHERITANCE,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	okDACL, err := windows.ACLFromEntries(okEntries, nil)
	if err != nil {
		t.Fatalf("ACLFromEntries(ok): %v", err)
	}
	if err := verifyDACL("secret", okDACL, allowed[0], allowed); err != nil {
		t.Fatalf("verifyDACL(owner-only) = %v, want nil", err)
	}

	// DACL granting BUILTIN\Users must be rejected with S-1-5-32-545.
	usersDACL, err := windows.ACLFromEntries(append(okEntries, windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.GENERIC_READ,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(usersSID),
		},
	}), nil)
	if err != nil {
		t.Fatalf("ACLFromEntries(users): %v", err)
	}
	if err := verifyDACL("secret", usersDACL, allowed[0], allowed); err == nil || !strings.Contains(err.Error(), "S-1-5-32-545") {
		t.Fatalf("verifyDACL(BUILTIN\\Users) = %v, want S-1-5-32-545 error", err)
	}

	// DACL granting Everyone must be rejected with S-1-1-0.
	worldDACL, err := windows.ACLFromEntries(append(okEntries, windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.GENERIC_READ,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(worldSID),
		},
	}), nil)
	if err != nil {
		t.Fatalf("ACLFromEntries(world): %v", err)
	}
	if err := verifyDACL("secret", worldDACL, allowed[0], allowed); err == nil || !strings.Contains(err.Error(), "S-1-1-0") {
		t.Fatalf("verifyDACL(Everyone) = %v, want S-1-1-0 error", err)
	}

	// INHERIT_ONLY_ACE for BUILTIN\Users does not apply to the object itself.
	inheritOnlyDACL, err := windows.ACLFromEntries(append(okEntries, windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.GENERIC_READ,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.OBJECT_INHERIT_ACE | windows.INHERIT_ONLY_ACE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(usersSID),
		},
	}), nil)
	if err != nil {
		t.Fatalf("ACLFromEntries(inheritOnly): %v", err)
	}
	if err := verifyDACL("secret", inheritOnlyDACL, allowed[0], allowed); err != nil {
		t.Fatalf("verifyDACL(inherit-only) = %v, want nil", err)
	}
}

func TestRestrictFileAndDirToOwnerOnSharedParent(t *testing.T) {
	t.Parallel()
	sharedParent := t.TempDir()
	grantBuiltinUsersInherited(t, sharedParent)

	// Confirm NTFS DACL mutations take effect (restricted sandboxes may
	// virtualize SetNamedSecurityInfo as a no-op).
	if err := VerifyOwnerOnly(sharedParent); err == nil {
		t.Skip("NTFS SetNamedSecurityInfo is a no-op in this environment")
	} else if !strings.Contains(err.Error(), "S-1-5-32-545") {
		t.Fatalf("VerifyOwnerOnly(sharedParent) = %v, want S-1-5-32-545 error", err)
	}

	// A file created in sharedParent inherits BUILTIN\Users even after os.Chmod(0o600).
	f := filepath.Join(sharedParent, "secret.key")
	if err := os.WriteFile(f, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOwnerOnly(f); err == nil || !strings.Contains(err.Error(), "S-1-5-32-545") {
		t.Fatalf("VerifyOwnerOnly(unrestricted file) = %v, want S-1-5-32-545 error", err)
	}

	// RestrictFileToOwner strips inherited ACEs on the file while leaving sharedParent untouched.
	if err := RestrictFileToOwner(f); err != nil {
		t.Fatalf("RestrictFileToOwner: %v", err)
	}
	if err := VerifyOwnerOnly(f); err != nil {
		t.Fatalf("VerifyOwnerOnly(restricted file) = %v, want nil", err)
	}
	if err := VerifyOwnerOnly(sharedParent); err == nil {
		t.Fatal("RestrictFileToOwner unexpectedly mutated sharedParent ACL")
	}

	// MkdirAllOwnerOnly on a new child dir protects it and files created inside from birth.
	newDir := filepath.Join(sharedParent, "owned-subdir")
	if err := MkdirAllOwnerOnly(newDir, 0o700); err != nil {
		t.Fatalf("MkdirAllOwnerOnly(newDir): %v", err)
	}
	if err := VerifyOwnerOnly(newDir); err != nil {
		t.Fatalf("VerifyOwnerOnly(newDir) = %v, want nil", err)
	}
	childFile := filepath.Join(newDir, "sock")
	if err := os.WriteFile(childFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifyOwnerOnly(childFile); err != nil {
		t.Fatalf("VerifyOwnerOnly(child in owned-subdir) = %v, want nil", err)
	}

	// MkdirAllOwnerOnly on an already-existing shared dir must NOT alter its ACL.
	if err := MkdirAllOwnerOnly(sharedParent, 0o700); err != nil {
		t.Fatalf("MkdirAllOwnerOnly(sharedParent): %v", err)
	}
	if err := VerifyOwnerOnly(sharedParent); err == nil {
		t.Fatal("MkdirAllOwnerOnly mutated an already-existing shared directory's ACL")
	}
}
