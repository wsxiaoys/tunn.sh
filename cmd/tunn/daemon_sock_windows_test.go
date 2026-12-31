//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
	"tunn.sh/internal/winacl"
)

func TestListenDaemonUnixSocketRestrictsNTFSACL(t *testing.T) {
	t.Parallel()
	// Keep path well under Windows' 107-byte AF_UNIX sun_path limit.
	sharedParent, err := os.MkdirTemp("", "td*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sharedParent) })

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

	// Case 1: Socket placed directly inside a pre-existing shared directory.
	sock := filepath.Join(sharedParent, "daemon.sock")
	ln, err := listenDaemonUnixSocket(sock)
	if err != nil {
		t.Fatalf("listenDaemonUnixSocket(%q): %v", sock, err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	})
	if err := winacl.VerifyOwnerOnly(sock); err != nil {
		t.Fatalf("VerifyOwnerOnly(daemon.sock) = %v, want nil", err)
	}
	if err := winacl.VerifyOwnerOnly(sharedParent); err == nil {
		t.Fatal("listenDaemonUnixSocket unexpectedly mutated pre-existing sharedParent ACL")
	}

	// Case 2: Socket placed inside a newly created state subdirectory.
	subDir := filepath.Join(sharedParent, "st")
	sock2 := filepath.Join(subDir, "daemon.sock")
	ln2, err := listenDaemonUnixSocket(sock2)
	if err != nil {
		t.Fatalf("listenDaemonUnixSocket(%q): %v", sock2, err)
	}
	t.Cleanup(func() {
		_ = ln2.Close()
		_ = os.Remove(sock2)
	})
	if err := winacl.VerifyOwnerOnly(subDir); err != nil {
		t.Fatalf("VerifyOwnerOnly(new state dir) = %v, want nil", err)
	}
	if err := winacl.VerifyOwnerOnly(sock2); err != nil {
		t.Fatalf("VerifyOwnerOnly(daemon.sock in new state dir) = %v, want nil", err)
	}
}
