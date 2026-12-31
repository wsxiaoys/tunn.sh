//go:build windows

package knownhosts

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openExclusiveKnownHostsFile(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // exclusive share mode -> concurrent opens hit ERROR_SHARING_VIOLATION
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile exclusive %s: %v", path, err)
	}
	return h
}

func TestCheckFileAndPinFileRetryTransientSharingViolationWindows(t *testing.T) {
	dir := t.TempDir()
	path := Path(dir)
	pub1, line1 := genEd25519Key(t)
	pub2, _ := genEd25519Key(t)

	if err := Ensure(path, "alpha.tunn", "22", line1); err != nil {
		t.Fatalf("seed Ensure: %v", err)
	}

	holdTransient := func() func() {
		h := openExclusiveKnownHostsFile(t, path)
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			time.Sleep(35 * time.Millisecond)
			_ = windows.CloseHandle(h)
		}()
		return func() { <-closed }
	}

	// 1. CheckFile (match) retries transient ERROR_SHARING_VIOLATION and succeeds.
	wait1 := holdTransient()
	res, err := CheckFile(path, "alpha.tunn:22", pub1, true)
	wait1()
	if err != nil || res.Status != CheckMatched {
		t.Fatalf("CheckFile(match) over transient lock = (%+v, %v), want (CheckMatched, nil)", res, err)
	}

	// 2. CheckFile (mismatch) retries transient lock and reports real path (not temp path).
	wait2 := holdTransient()
	res, err = CheckFile(path, "alpha.tunn:22", pub2, true)
	wait2()
	if err != nil || res.Status != CheckMismatch || res.KeyErr == nil || len(res.KeyErr.Want) == 0 {
		t.Fatalf("CheckFile(mismatch) over transient lock = (%+v, %v), want CheckMismatch with Want", res, err)
	}
	if gotFile := res.KeyErr.Want[0].Filename; gotFile != path {
		t.Fatalf("KeyError filename = %q, want %q", gotFile, path)
	}

	// 3. PinFile retries transient ERROR_SHARING_VIOLATION when reading existing entries.
	wait3 := holdTransient()
	err = PinFile(path, "known_hosts.lock", "known_hosts.*.tmp", "beta.tunn:22", pub2)
	wait3()
	if err != nil {
		t.Fatalf("PinFile over transient lock failed: %v", err)
	}
	if res, err := CheckFile(path, "alpha.tunn:22", pub1, true); err != nil || res.Status != CheckMatched {
		t.Fatalf("alpha after PinFile = (%+v, %v), want (CheckMatched, nil)", res, err)
	}
	if res, err := CheckFile(path, "beta.tunn:22", pub2, true); err != nil || res.Status != CheckMatched {
		t.Fatalf("beta after PinFile = (%+v, %v), want (CheckMatched, nil)", res, err)
	}

	// 4. Revoked entry on Windows also reports the real path (not temp path).
	revPath := Path(t.TempDir())
	if err := os.WriteFile(revPath, []byte("@revoked alpha.tunn "+line1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	revRes, err := CheckFile(revPath, "alpha.tunn:22", pub1, true)
	if err != nil || revRes.Status != CheckRevoked || revRes.Revoked == nil {
		t.Fatalf("CheckFile(revoked) = (%+v, %v), want CheckRevoked", revRes, err)
	}
	if gotFile := revRes.Revoked.Revoked.Filename; gotFile != revPath {
		t.Fatalf("RevokedError filename = %q, want %q", gotFile, revPath)
	}

	// 5. Persistent exclusive lock returns ERROR_SHARING_VIOLATION after bounded retries.
	hPersist := openExclusiveKnownHostsFile(t, path)
	_, err = CheckFile(path, "alpha.tunn:22", pub1, true)
	_ = windows.CloseHandle(hPersist)
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("CheckFile over persistent lock err = %v, want ERROR_SHARING_VIOLATION", err)
	}
}
