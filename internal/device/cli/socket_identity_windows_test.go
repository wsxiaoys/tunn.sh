//go:build windows

package cli

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
	"tunn.sh/internal/winacl"
)

func TestWinSignalSocketACL(t *testing.T) {
	t.Parallel()
	// Keep path well under Windows' 107-byte AF_UNIX sun_path limit.
	sharedParent, err := os.MkdirTemp("", "ts*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sharedParent) })

	// Grant BUILTIN\Users inheritable access on sharedParent to simulate C:\Temp.
	sd, err := windows.GetNamedSecurityInfo(sharedParent, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo: %v", err)
	}
	existing, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("sd.DACL: %v", err)
	}
	usersSID, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid: %v", err)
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
	if err := windows.SetNamedSecurityInfo(sharedParent, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatalf("SetNamedSecurityInfo: %v", err)
	}
	if err := winacl.VerifyOwnerOnly(sharedParent); err == nil {
		t.Skip("NTFS SetNamedSecurityInfo is virtualized/no-op in this environment")
	}

	sock := filepath.Join(sharedParent, "signal-test.sock")
	ln, err := listenAndPlaceSignalSocket(sock)
	if err != nil {
		t.Fatalf("listenAndPlaceSignalSocket(%q): %v", sock, err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	})

	if err := winacl.VerifyOwnerOnly(sock); err != nil {
		t.Fatalf("VerifyOwnerOnly(signal socket) = %v, want nil", err)
	}
	if err := winacl.VerifyOwnerOnly(sharedParent); err == nil {
		t.Fatal("listenAndPlaceSignalSocket unexpectedly mutated sharedParent ACL")
	}
}
