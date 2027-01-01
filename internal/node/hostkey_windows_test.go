//go:build windows

package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"

	"tunn.sh/internal/winacl"
)

func grantBuiltinUsersOnPath(t *testing.T, p string, inheritance uint32) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", p, err)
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
		Inheritance:       inheritance,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(usersSID),
		},
	}}, existing)
	if err != nil {
		t.Fatalf("ACLFromEntries: %v", err)
	}
	if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatalf("SetNamedSecurityInfo(%s): %v", p, err)
	}
}

func TestWindowsEnsureHostKeyACLsAndOpenSSH(t *testing.T) {
	t.Parallel()
	sharedParent := t.TempDir()
	grantBuiltinUsersOnPath(t, sharedParent, windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT)
	if err := winacl.VerifyOwnerOnly(sharedParent); err == nil {
		t.Skip("NTFS SetNamedSecurityInfo is virtualized/no-op in this environment")
	}

	dataDir := filepath.Join(sharedParent, "data")
	keyPath, _, hostPub, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatalf("EnsureHostKey: %v", err)
	}

	// host_ed25519 must have a protected owner-only NTFS DACL while sharedParent remains untouched.
	if err := winacl.VerifyOwnerOnly(keyPath); err != nil {
		t.Fatalf("VerifyOwnerOnly(host_ed25519) = %v, want nil", err)
	}
	if err := winacl.VerifyOwnerOnly(sharedParent); err == nil {
		t.Fatal("EnsureHostKey unexpectedly mutated sharedParent ACL")
	}

	cfg := Config{Server: "tunn.sh", SSH: []string{"ssh.exe"}, DataDir: dataDir}
	if err := CheckIdentity(cfg); err != nil {
		t.Fatalf("CheckIdentity(restricted host_ed25519) = %v, want nil", err)
	}

	// If an existing host_ed25519 has loose NTFS ACLs, CheckIdentity flags it
	// and EnsureHostKey tightens it on reload.
	grantBuiltinUsersOnPath(t, keyPath, windows.NO_INHERITANCE)
	if err := CheckIdentity(cfg); err == nil || !strings.Contains(err.Error(), "S-1-5-32-545") {
		t.Fatalf("CheckIdentity(loose ACL host_ed25519) = %v, want S-1-5-32-545 error", err)
	}
	if _, _, _, err := EnsureHostKey(dataDir); err != nil {
		t.Fatalf("EnsureHostKey(reload tighten): %v", err)
	}
	if err := CheckIdentity(cfg); err != nil {
		t.Fatalf("CheckIdentity(after EnsureHostKey tighten) = %v, want nil", err)
	}

	// Verify real Win32-OpenSSH accepts host_ed25519 without UNPROTECTED PRIVATE KEY FILE!
	sshBin, err := exec.LookPath("ssh.exe")
	if err != nil {
		t.Skip("ssh.exe not found")
	}
	_, srvPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvSigner, err := ssh.NewSignerFromKey(srvPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), hostPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, os.ErrPermission
		},
	}
	srvCfg.AddHostKey(srvSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
		if err != nil {
			return
		}
		defer sc.Close()
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			ch, chReqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go func() {
				defer ch.Close()
				for req := range chReqs {
					if req.Type == "exec" {
						_ = req.Reply(true, nil)
						_, _ = ch.Write([]byte("AUTH_OK\n"))
						_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
						return
					}
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
				}
			}()
		}
	}()

	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	args := append(HostKeySSHArgs(sshBin, keyPath)[1:],
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=NUL",
		"-o", "BatchMode=yes",
		"-p", port,
		"127.0.0.1",
		"echo ok",
	)
	out, err := exec.Command(sshBin, args...).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "AUTH_OK") {
		t.Fatalf("Win32-OpenSSH with EnsureHostKey failed: err=%v out=%q", err, string(out))
	}
}
