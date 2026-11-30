// Package updatesig is the offline trust anchor for `tunn` client self-updates.
//
// A node (or a caller's background `tunn _sync`) replaces its own binary with
// the one the relay serves, but the relay is an online component: a compromised
// relay could hand out a malicious binary or roll a node back to an older
// release. The sha256 the relay also serves only defends against transport
// corruption, since the same server supplies both the binary and its digest.
//
// This package decouples that trust: release binaries are signed offline with
// an Ed25519 key the operator holds, and the client verifies the signature plus
// a strictly monotonic version before it will rename the download over
// $cache/tunn. The public key(s) and the running build's version are baked into
// the binary at release time with -ldflags -X; in a dev/local build both are
// empty, so verification is skipped cleanly and `make dev` / `go test` stay
// green without an offline key.
package updatesig

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// manifestPrefix namespaces the signed message so a signature can never be
// replayed as some other Ed25519-signed artefact.
const manifestPrefix = "tunn-update-v1"

// SigFile is the sidecar (<binary>.sig) published next to a release client
// binary, and the shape served to a client over the relay. Version, Platform
// and SHA256 are the signed claims; Sig is the Ed25519 signature over
// Manifest(Platform, SHA256, Version), base64 (std) encoded.
type SigFile struct {
	Version  uint64 `json:"version"`
	Platform string `json:"platform"`
	SHA256   string `json:"sha256"`
	Sig      string `json:"sig"`
}

// BuildVersion is the running build's monotonic version, injected at release
// time with
//
//	-ldflags -X tunn.sh/internal/updatesig.BuildVersion=<uint64>
//
// It defaults to "0" (dev/local), which is the floor for the anti-downgrade
// check: a signed release carries a strictly greater version.
var BuildVersion = "0"

// TrustedPubKeys is a comma-separated list of base64 (std) Ed25519 public keys
// trusted to sign updates, injected at release time with
//
//	-ldflags -X tunn.sh/internal/updatesig.TrustedPubKeys=<k1,k2>
//
// A comma-separated list supports key rotation: any one key validating the
// signature is enough. Empty (the dev/local default) skips verification
// entirely.
var TrustedPubKeys = ""

// PlatformForBinary recognizes the release artifact names tunn-<os>-<arch> and
// returns "<os>/<arch>". It is the single decoder of the release artifact
// naming, shared by the server (which serves those files) and the offline
// signer (which signs them), so the platform a signature binds is the same one
// the server keys it by.
func PlatformForBinary(name string) (string, bool) {
	if !strings.HasPrefix(name, "tunn-") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(name, "tunn-"), "-")
	if len(parts) != 2 {
		return "", false
	}
	switch parts[0] {
	case "linux", "darwin":
	default:
		return "", false
	}
	switch parts[1] {
	case "amd64", "arm64":
	default:
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

// Manifest is the canonical byte string a signature binds: the versioned
// namespace, the platform, the sha256 hex digest, and the monotonic version,
// newline separated. Binding the version is what makes a rollback detectable —
// lowering it invalidates the signature.
func Manifest(platform, sha256hex string, version uint64) []byte {
	return []byte(fmt.Sprintf("%s\n%s\n%s\n%d\n", manifestPrefix, platform, sha256hex, version))
}

// Sign returns the sidecar for a release binary: the signed claims plus the
// Ed25519 signature over their manifest.
func Sign(priv ed25519.PrivateKey, platform, sha256hex string, version uint64) (SigFile, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return SigFile{}, fmt.Errorf("updatesig: bad private key size %d", len(priv))
	}
	sig := ed25519.Sign(priv, Manifest(platform, sha256hex, version))
	return SigFile{
		Version:  version,
		Platform: platform,
		SHA256:   sha256hex,
		Sig:      base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// Marshal renders the sidecar as the JSON written to <binary>.sig.
func (s SigFile) Marshal() ([]byte, error) { return json.MarshalIndent(s, "", "  ") }

// Parse reads a <binary>.sig sidecar.
func Parse(b []byte) (SigFile, error) {
	var s SigFile
	if err := json.Unmarshal(b, &s); err != nil {
		return SigFile{}, fmt.Errorf("updatesig: parse sidecar: %w", err)
	}
	return s, nil
}

// Verify checks a sidecar against the expected update and the running build's
// version. It requires, in order: a strictly greater version than curVersion
// (anti-downgrade), a matching platform and sha256, and a signature valid under
// at least one of pubKeys. A malformed, missing or unverifiable signature is an
// error.
func Verify(pubKeys []ed25519.PublicKey, platform, sha256hex string, curVersion uint64, sig SigFile) error {
	if sig.Version <= curVersion {
		return fmt.Errorf("updatesig: refusing downgrade: version %d is not greater than the running version %d", sig.Version, curVersion)
	}
	if sig.Platform != platform {
		return fmt.Errorf("updatesig: platform mismatch: signed %q, expected %q", sig.Platform, platform)
	}
	if !strings.EqualFold(sig.SHA256, sha256hex) {
		return fmt.Errorf("updatesig: sha256 mismatch: signed %q, expected %q", sig.SHA256, sha256hex)
	}
	raw, err := base64.StdEncoding.DecodeString(sig.Sig)
	if err != nil || len(raw) == 0 {
		return errors.New("updatesig: missing or malformed signature")
	}
	if len(pubKeys) == 0 {
		return errors.New("updatesig: no trusted public keys configured")
	}
	msg := Manifest(platform, sha256hex, sig.Version)
	for _, k := range pubKeys {
		if ed25519.Verify(k, msg, raw) {
			return nil
		}
	}
	return errors.New("updatesig: signature does not verify under any trusted public key")
}

// Version parses the embedded monotonic build version, defaulting to 0 for an
// unset or malformed injection.
func Version() uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(BuildVersion), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// Configured reports whether any trusted public keys are compiled in. False in
// a dev/local build, where verification is skipped.
func Configured() bool { return strings.TrimSpace(TrustedPubKeys) != "" }

// Keys parses the embedded trusted public keys. It is an error when keys are
// configured but none parse — a fail-closed posture, so a bad release build
// refuses updates instead of silently trusting everything.
func Keys() ([]ed25519.PublicKey, error) {
	if !Configured() {
		return nil, nil
	}
	var keys []ed25519.PublicKey
	for _, f := range strings.Split(TrustedPubKeys, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(f)
		if err != nil {
			return nil, fmt.Errorf("updatesig: trusted public key %q is not base64: %w", f, err)
		}
		if len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("updatesig: trusted public key %q has size %d, want %d", f, len(raw), ed25519.PublicKeySize)
		}
		keys = append(keys, ed25519.PublicKey(raw))
	}
	if len(keys) == 0 {
		return nil, errors.New("updatesig: TrustedPubKeys is set but lists no usable key")
	}
	return keys, nil
}

// VerifyUpdate verifies an update the relay served against the embedded keys
// and build version. It is a no-op (nil) when no trusted keys are configured,
// so a dev/local build proceeds; otherwise a missing, malformed, mismatched or
// downgraded signature is rejected.
func VerifyUpdate(platform, sha256hex string, version uint64, sigB64 string) error {
	if !Configured() {
		return nil
	}
	keys, err := Keys()
	if err != nil {
		return err
	}
	return Verify(keys, platform, sha256hex, Version(), SigFile{
		Version:  version,
		Platform: platform,
		SHA256:   sha256hex,
		Sig:      sigB64,
	})
}
