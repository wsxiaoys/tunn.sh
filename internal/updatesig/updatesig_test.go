package updatesig

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func keypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

const (
	platform = "linux/amd64"
	sha      = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// A signature produced by Sign verifies for the same claim and a lower running
// version.
func TestSignVerifyRoundTrip(t *testing.T) {
	pub, priv := keypair(t)
	sig, err := Sign(priv, platform, sha, 42)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if sig.Version != 42 || sig.Platform != platform || sig.SHA256 != sha || sig.Sig == "" {
		t.Fatalf("Sign returned an incomplete sidecar: %+v", sig)
	}
	if err := Verify([]ed25519.PublicKey{pub}, platform, sha, 41, sig); err != nil {
		t.Fatalf("Verify(valid) = %v, want nil", err)
	}
}

// The sidecar round-trips through JSON, the form written to <binary>.sig and
// carried on the wire.
func TestMarshalParseRoundTrip(t *testing.T) {
	_, priv := keypair(t)
	sig, err := Sign(priv, platform, sha, 7)
	if err != nil {
		t.Fatal(err)
	}
	b, err := sig.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got != sig {
		t.Fatalf("round trip = %+v, want %+v", got, sig)
	}
}

// A signature from an untrusted key is rejected.
func TestVerifyWrongKeyFails(t *testing.T) {
	_, priv := keypair(t)
	other, _ := keypair(t)
	sig, _ := Sign(priv, platform, sha, 42)
	if err := Verify([]ed25519.PublicKey{other}, platform, sha, 0, sig); err == nil {
		t.Fatal("Verify accepted a signature from an untrusted key")
	}
}

// A tampered sha256 or platform claim is rejected, even though the signature
// itself is well formed over the original claim.
func TestVerifyTamperedClaimFails(t *testing.T) {
	pub, priv := keypair(t)
	sig, _ := Sign(priv, platform, sha, 42)
	if err := Verify([]ed25519.PublicKey{pub}, platform, strings.Repeat("f", 64), 0, sig); err == nil {
		t.Fatal("Verify accepted a mismatched sha256")
	}
	if err := Verify([]ed25519.PublicKey{pub}, "darwin/arm64", sha, 0, sig); err == nil {
		t.Fatal("Verify accepted a mismatched platform")
	}
}

// A version at or below the running version is rejected: no equal, no rollback.
func TestVerifyDowngradeFails(t *testing.T) {
	pub, priv := keypair(t)
	sig, _ := Sign(priv, platform, sha, 42)
	if err := Verify([]ed25519.PublicKey{pub}, platform, sha, 42, sig); err == nil {
		t.Fatal("Verify accepted an equal version (must be strictly increasing)")
	}
	if err := Verify([]ed25519.PublicKey{pub}, platform, sha, 100, sig); err == nil {
		t.Fatal("Verify accepted a downgrade")
	}
}

// With two trusted keys, either one validating is enough — the key-rotation
// path.
func TestVerifyKeyRotation(t *testing.T) {
	old, _ := keypair(t)
	newPub, newPriv := keypair(t)
	sig, _ := Sign(newPriv, platform, sha, 42)
	if err := Verify([]ed25519.PublicKey{old, newPub}, platform, sha, 0, sig); err != nil {
		t.Fatalf("Verify with a rotated key in the list = %v, want nil", err)
	}
}

// A missing or malformed signature is rejected when keys are configured.
func TestVerifyMissingSignatureFails(t *testing.T) {
	pub, _ := keypair(t)
	if err := Verify([]ed25519.PublicKey{pub}, platform, sha, 0, SigFile{Version: 42, Platform: platform, SHA256: sha}); err == nil {
		t.Fatal("Verify accepted an empty signature")
	}
	if err := Verify([]ed25519.PublicKey{pub}, platform, sha, 0, SigFile{Version: 42, Platform: platform, SHA256: sha, Sig: "not-base64!!"}); err == nil {
		t.Fatal("Verify accepted a malformed signature")
	}
}

// With no trusted keys, VerifyUpdate is a clean no-op (dev/local builds); with
// keys configured, an unsigned update is rejected.
func TestVerifyUpdateDevVsConfigured(t *testing.T) {
	savedKeys, savedVer := TrustedPubKeys, BuildVersion
	t.Cleanup(func() { TrustedPubKeys, BuildVersion = savedKeys, savedVer })

	TrustedPubKeys, BuildVersion = "", "5"
	if err := VerifyUpdate(platform, sha, 99, ""); err != nil {
		t.Fatalf("VerifyUpdate with no keys = %v, want nil (skip)", err)
	}

	pub, priv := keypair(t)
	TrustedPubKeys = base64.StdEncoding.EncodeToString(pub)
	BuildVersion = "5"
	if err := VerifyUpdate(platform, sha, 99, ""); err == nil {
		t.Fatal("VerifyUpdate accepted an unsigned update with keys configured")
	}
	sig, _ := Sign(priv, platform, sha, 99)
	if err := VerifyUpdate(platform, sha, 99, sig.Sig); err != nil {
		t.Fatalf("VerifyUpdate(signed) = %v, want nil", err)
	}
	// A version the running build already has is refused.
	if err := VerifyUpdate(platform, sha, 5, sig.Sig); err == nil {
		t.Fatal("VerifyUpdate accepted a non-increasing version")
	}
}

// Keys fail closed: configured-but-unparseable must error, not silently trust.
func TestKeysFailsClosed(t *testing.T) {
	saved := TrustedPubKeys
	t.Cleanup(func() { TrustedPubKeys = saved })

	TrustedPubKeys = "not-base64!!"
	if _, err := Keys(); err == nil {
		t.Fatal("Keys accepted a non-base64 key")
	}
	TrustedPubKeys = base64.StdEncoding.EncodeToString([]byte("short"))
	if _, err := Keys(); err == nil {
		t.Fatal("Keys accepted a wrong-size key")
	}
	TrustedPubKeys = ""
	if k, err := Keys(); err != nil || k != nil {
		t.Fatalf("Keys() with none configured = %v, %v; want nil, nil", k, err)
	}
	if Configured() {
		t.Fatal("Configured() = true with no keys")
	}
}

// PlatformForBinary decodes the release artifact naming the server and the
// signer share.
func TestPlatformForBinary(t *testing.T) {
	cases := map[string]string{
		"tunn-linux-amd64":  "linux/amd64",
		"tunn-linux-arm64":  "linux/arm64",
		"tunn-darwin-arm64": "darwin/arm64",
	}
	for name, want := range cases {
		if got, ok := PlatformForBinary(name); !ok || got != want {
			t.Errorf("PlatformForBinary(%q) = %q, %v; want %q, true", name, got, ok, want)
		}
	}
	for _, bad := range []string{"tunn.sh-linux-amd64", "tunn-windows-amd64", "tunn-linux-386", "tunn-linux-amd64.sig", "tunn-linux", "tunn-"} {
		if got, ok := PlatformForBinary(bad); ok {
			t.Errorf("PlatformForBinary(%q) = %q, true; want reject", bad, got)
		}
	}
}

// Version parses the injected string and defaults malformed input to 0.
func TestVersionParse(t *testing.T) {
	saved := BuildVersion
	t.Cleanup(func() { BuildVersion = saved })
	for in, want := range map[string]uint64{"": 0, "0": 0, " 12 ": 12, "garbage": 0, "20260101120000": 20260101120000} {
		BuildVersion = in
		if got := Version(); got != want {
			t.Errorf("Version() with %q = %d, want %d", in, got, want)
		}
	}
}
