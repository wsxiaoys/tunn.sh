package knownhosts

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"
)

func genEd25519Key(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return spub, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(spub)))
}

func TestPath(t *testing.T) {
	t.Parallel()
	if got := Path(""); got != "" {
		t.Errorf("Path(\"\") = %q, want empty", got)
	}
	if got := Path("   "); got != "" {
		t.Errorf("Path(\"   \") = %q, want empty", got)
	}
	want := filepath.Join("/tmp/tunn-data", FileName)
	if got := Path("/tmp/tunn-data"); got != want {
		t.Errorf("Path = %q, want %q", got, want)
	}
}

func TestEnsureFirstTimeAndIdempotent(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested", "data")
	path := Path(dir)
	_, keyLine := genEd25519Key(t)

	if err := Ensure(path, "GPU.TUNN.", "", keyLine); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("dir mode = %v (err %v), want 0700", fi.Mode().Perm(), err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("file mode = %v (err %v), want 0600", fi.Mode().Perm(), err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "gpu.tunn " + keyLine + "\n"
	if string(got) != want {
		t.Fatalf("known_hosts =\n%q\nwant:\n%q", string(got), want)
	}

	// Repeat with same key and explicit port 22: must be idempotent, no duplicate.
	if err := Ensure(path, "gpu.tunn", "22", keyLine); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	got2, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got2) != want {
		t.Fatalf("second Ensure modified file:\ngot:  %q\nwant: %q", string(got2), want)
	}
}

func TestEnsureMismatchPreservesOriginal(t *testing.T) {
	t.Parallel()
	path := Path(t.TempDir())
	_, key1 := genEd25519Key(t)
	_, key2 := genEd25519Key(t)

	if err := Ensure(path, "builder.tunn", "22", key1); err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	err = Ensure(path, "builder.tunn", "22", key2)
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("mismatch Ensure err = %v, want ErrHostKeyMismatch", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(orig) {
		t.Fatalf("file changed on mismatch:\ngot:  %q\nwant: %q", string(after), string(orig))
	}
}

func TestEnsureHashedEntry(t *testing.T) {
	t.Parallel()
	path := Path(t.TempDir())
	pub1, key1 := genEd25519Key(t)
	_, key2 := genEd25519Key(t)

	hashed := xknownhosts.HashHostname("gpu.tunn")
	orig := hashed + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub1))) + "\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	// Matching hashed entry -> idempotent no-op.
	if err := Ensure(path, "gpu.tunn", "22", key1); err != nil {
		t.Fatalf("matching hashed Ensure: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != orig {
		t.Fatalf("matching hashed Ensure modified file:\ngot:  %q\nwant: %q", string(after), orig)
	}

	// Mismatching hashed entry -> ErrHostKeyMismatch and file untouched.
	err = Ensure(path, "gpu.tunn", "22", key2)
	if !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("mismatching hashed Ensure err = %v, want ErrHostKeyMismatch", err)
	}
	after2, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after2) != orig {
		t.Fatalf("mismatching hashed Ensure modified file:\ngot:  %q\nwant: %q", string(after2), orig)
	}
}

func TestEnsureNon22Port(t *testing.T) {
	t.Parallel()
	path := Path(t.TempDir())
	_, key1 := genEd25519Key(t)
	_, key2 := genEd25519Key(t)

	if err := Ensure(path, "node.tunn", "2222", key1); err != nil {
		t.Fatalf("Ensure port 2222: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "[node.tunn]:2222 " + key1 + "\n"
	if string(got) != want {
		t.Fatalf("port 2222 known_hosts =\n%q\nwant:\n%q", string(got), want)
	}

	// Repeat matches.
	if err := Ensure(path, "node.tunn", "2222", key1); err != nil {
		t.Fatalf("repeat port 2222: %v", err)
	}
	// Different key on same port fails closed.
	if err := Ensure(path, "node.tunn", "2222", key2); !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("mismatch port 2222 err = %v, want ErrHostKeyMismatch", err)
	}
	// Port 22 on the same host is independent and appends cleanly.
	if err := Ensure(path, "node.tunn", "22", key2); err != nil {
		t.Fatalf("Ensure port 22: %v", err)
	}
	got2, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want2 := want + "node.tunn " + key2 + "\n"
	if string(got2) != want2 {
		t.Fatalf("port 2222+22 known_hosts =\n%q\nwant:\n%q", string(got2), want2)
	}
}

func TestEnsurePreservesCommentsAndMissingNewline(t *testing.T) {
	t.Parallel()
	path := Path(t.TempDir())
	_, key1 := genEd25519Key(t)
	_, key2 := genEd25519Key(t)

	initial := "# managed by tunn.sh\nalpha.tunn " + key1 // deliberately no trailing newline
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Ensure(path, "beta.tunn", "22", key2); err != nil {
		t.Fatalf("Ensure beta: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := initial + "\nbeta.tunn " + key2 + "\n"
	if string(got) != want {
		t.Fatalf("known_hosts =\n%q\nwant:\n%q", string(got), want)
	}
}

func TestEnsureValidation(t *testing.T) {
	t.Parallel()
	path := Path(t.TempDir())
	_, validKey := genEd25519Key(t)

	// Generate a non-ed25519 (ECDSA) key to verify rejection.
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPub, err := ssh.NewPublicKey(&ecPriv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	ecdsaKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ecPub)))

	if err := Ensure("", "gpu.tunn", "22", validKey); err == nil {
		t.Error("empty path should fail")
	}

	badTargets := []string{
		"",
		"gpu",
		"example.com",
		".tunn",
		"a.b.tunn",
		"*.tunn",
		"gpu .tunn",
		"gpu.tunn\nevil.tunn",
		"-bad.tunn",
	}
	for _, target := range badTargets {
		if err := Ensure(path, target, "22", validKey); err == nil {
			t.Errorf("target %q should fail", target)
		}
	}

	badPorts := []string{"0", "-1", "+22", "65536", "abc", "22 23"}
	for _, port := range badPorts {
		if err := Ensure(path, "gpu.tunn", port, validKey); err == nil {
			t.Errorf("port %q should fail", port)
		}
	}

	badKeys := []string{
		"",
		"not-a-key",
		"ssh-ed25519 AAAA",
		ecdsaKey,
		"cert-authority " + validKey,
		validKey + "\n" + validKey,
	}
	for _, k := range badKeys {
		if err := Ensure(path, "gpu.tunn", "22", k); err == nil {
			t.Errorf("key %q should fail", k)
		}
	}
}

func TestEnsureConcurrent(t *testing.T) {
	t.Parallel()
	path := Path(t.TempDir())

	const n = 16
	keys := make([]string, n)
	for i := 0; i < n; i++ {
		_, keys[i] = genEd25519Key(t)
	}

	var wg sync.WaitGroup
	errs := make(chan error, n*2)
	for i := 0; i < n; i++ {
		host := fmt.Sprintf("node-%d.tunn", i)
		key := keys[i]
		// Launch two concurrent writers per host to test both concurrent
		// distinct additions and concurrent duplicate additions.
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := Ensure(path, host, "22", key); err != nil {
					errs <- err
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Ensure error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != n {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), n, string(data))
	}
	for i := 0; i < n; i++ {
		want := fmt.Sprintf("node-%d.tunn %s", i, keys[i])
		if !strings.Contains(string(data), want) {
			t.Errorf("missing line %q", want)
		}
	}
}

func TestEnsureBOMHandling(t *testing.T) {
	t.Parallel()

	assertNoTempLeftovers := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, ent := range entries {
			if strings.Contains(ent.Name(), ".tmp") {
				t.Errorf("leftover temp file in %s: %s", dir, ent.Name())
			}
		}
	}

	t.Run("utf8_bom_mismatch_fails_closed_without_modifying_file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := Path(dir)
		_, key1 := genEd25519Key(t)
		_, key2 := genEd25519Key(t)

		orig := append([]byte{0xEF, 0xBB, 0xBF}, []byte("gpu.tunn "+key1+"\n")...)
		if err := os.WriteFile(path, orig, 0o600); err != nil {
			t.Fatal(err)
		}

		err := Ensure(path, "gpu.tunn", "22", key2)
		if !errors.Is(err, ErrHostKeyMismatch) {
			t.Fatalf("Ensure err = %v, want ErrHostKeyMismatch", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, orig) {
			t.Fatalf("file changed on UTF-8 BOM mismatch:\ngot:  %x\nwant: %x", got, orig)
		}
		assertNoTempLeftovers(t, dir)
	})

	t.Run("utf8_bom_match_strips_bom_on_disk", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := Path(dir)
		pub1, key1 := genEd25519Key(t)

		stripped := []byte("gpu.tunn " + key1 + "\n")
		orig := append([]byte{0xEF, 0xBB, 0xBF}, stripped...)
		if err := os.WriteFile(path, orig, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := Ensure(path, "gpu.tunn", "22", key1); err != nil {
			t.Fatalf("Ensure matching UTF-8 BOM: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, stripped) {
			t.Fatalf("known_hosts after UTF-8 BOM match = %q, want %q", string(got), string(stripped))
		}
		// Standard xknownhosts.New must now match line 1 directly.
		cb, err := xknownhosts.New(path)
		if err != nil {
			t.Fatalf("xknownhosts.New: %v", err)
		}
		if err := cb("gpu.tunn:22", &net.TCPAddr{}, pub1); err != nil {
			t.Fatalf("xknownhosts callback after BOM strip: %v", err)
		}
		assertNoTempLeftovers(t, dir)
	})

	t.Run("utf8_bom_different_host_strips_bom_and_appends", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := Path(dir)
		_, key1 := genEd25519Key(t)
		_, key2 := genEd25519Key(t)

		line1 := "alpha.tunn " + key1 + "\n"
		orig := append([]byte{0xEF, 0xBB, 0xBF}, []byte(line1)...)
		if err := os.WriteFile(path, orig, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := Ensure(path, "beta.tunn", "22", key2); err != nil {
			t.Fatalf("Ensure append with UTF-8 BOM: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := line1 + "beta.tunn " + key2 + "\n"
		if string(got) != want {
			t.Fatalf("known_hosts = %q, want %q", string(got), want)
		}
		assertNoTempLeftovers(t, dir)
	})

	t.Run("utf8_bom_only_file_rewritten_cleanly", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := Path(dir)
		_, key1 := genEd25519Key(t)

		if err := os.WriteFile(path, []byte{0xEF, 0xBB, 0xBF}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Ensure(path, "gpu.tunn", "22", key1); err != nil {
			t.Fatalf("Ensure on BOM-only file: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "gpu.tunn " + key1 + "\n"
		if string(got) != want {
			t.Fatalf("known_hosts = %q, want %q", string(got), want)
		}
		assertNoTempLeftovers(t, dir)
	})

	for _, tc := range []struct {
		name string
		bom  []byte
	}{
		{"utf16le", []byte{0xFF, 0xFE}},
		{"utf16be", []byte{0xFE, 0xFF}},
	} {
		t.Run(tc.name+"_bom_rejected_fail_closed", func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := Path(dir)
			_, key1 := genEd25519Key(t)

			orig := append(append([]byte(nil), tc.bom...), []byte("g\x00p\x00u\x00")...)
			if err := os.WriteFile(path, orig, 0o600); err != nil {
				t.Fatal(err)
			}

			err := Ensure(path, "gpu.tunn", "22", key1)
			if err == nil {
				t.Fatalf("Ensure on %s BOM succeeded, want error", tc.name)
			}
			if !strings.Contains(err.Error(), "UTF-16") {
				t.Fatalf("Ensure err = %v, want UTF-16 diagnostic", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, orig) {
				t.Fatalf("file changed on %s BOM rejection:\ngot:  %x\nwant: %x", tc.name, got, orig)
			}
			assertNoTempLeftovers(t, dir)
		})
	}
}

func TestVerify(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := Path(dir)
	pub1, line1 := genEd25519Key(t)
	pub2, _ := genEd25519Key(t)

	// Missing file -> ErrHostKeyUnknown without creating file.
	if err := Verify(path, "gpu.tunn", "22", pub1); !errors.Is(err, ErrHostKeyUnknown) {
		t.Fatalf("Verify(missing) = %v, want ErrHostKeyUnknown", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Verify created missing file: stat err = %v", err)
	}

	// Pin pub1 for gpu.tunn.
	if err := Ensure(path, "gpu.tunn", "22", line1); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	// Matching key -> nil.
	if err := Verify(path, "GPU.TUNN.", "", pub1); err != nil {
		t.Fatalf("Verify(match) = %v, want nil", err)
	}

	// Mismatched key -> ErrHostKeyMismatch.
	if err := Verify(path, "gpu.tunn", "22", pub2); !errors.Is(err, ErrHostKeyMismatch) {
		t.Fatalf("Verify(mismatch) = %v, want ErrHostKeyMismatch", err)
	}

	// Different host not in file -> ErrHostKeyUnknown.
	if err := Verify(path, "other.tunn", "22", pub1); !errors.Is(err, ErrHostKeyUnknown) {
		t.Fatalf("Verify(other host) = %v, want ErrHostKeyUnknown", err)
	}

	// UTF-8 BOM file still verifies without mutating the file.
	bomPath := filepath.Join(dir, "known_hosts_bom")
	bomData := append(append([]byte(nil), utf8BOM...), []byte("gpu.tunn "+line1+"\n")...)
	if err := os.WriteFile(bomPath, bomData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(bomPath, "gpu.tunn", "22", pub1); err != nil {
		t.Fatalf("Verify(utf8 BOM) = %v, want nil", err)
	}
	after, err := os.ReadFile(bomPath)
	if err != nil || !bytes.Equal(after, bomData) {
		t.Fatalf("Verify(utf8 BOM) mutated file")
	}
}
