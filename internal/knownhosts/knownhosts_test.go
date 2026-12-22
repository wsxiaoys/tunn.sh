package knownhosts

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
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
