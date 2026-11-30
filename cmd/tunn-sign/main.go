// Command tunn-sign is the offline release signer for `tunn` client binaries.
//
// It is the other half of internal/updatesig: the operator runs it once per
// release, on a machine holding the Ed25519 private key, to write a
// dist/tunn-<os>-<arch>.sig sidecar next to each client binary. The server then
// serves those sidecars and a node verifies them before it replaces itself, so
// a compromised relay can neither push a malicious binary nor roll a node back
// to an older release.
//
// The private key never enters the repository or CI. `keygen` writes a fresh
// key, `sign` uses one; `make sign-updates` no-ops (exit 0) when
// TUNN_SIGN_KEY_FILE is unset, so a from-source build needs no key.
//
// Usage:
//
//	tunn-sign keygen [--out <path>]            # new key; prints the public key
//	tunn-sign sign --key <file> --dist <dir>   # sign every tunn-<os>-<arch>
//	tunn-sign sign --key <file> <binary>...    # or name them explicitly
//
// Environment:
//
//	TUNN_SIGN_KEY_FILE  default --key (path to the base64 Ed25519 seed)
//	UPDATE_VERSION      default --version (monotonic uint64; default is the
//	                    current UTC time as YYYYMMDDHHMMSS)
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/updatesig"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "keygen":
		runKeygen(os.Args[2:])
	case "sign":
		runSign(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage:")
	fmt.Fprintln(os.Stderr, "  tunn-sign keygen [--out <path>]")
	fmt.Fprintln(os.Stderr, "  tunn-sign sign --key <file> (--dist <dir> | <binary>...) [--version N]")
	os.Exit(2)
}

// runKeygen writes a fresh Ed25519 private key (base64 of the 32-byte seed) and
// prints the public key to embed via -ldflags. The key file is created 0600.
func runKeygen(args []string) {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := fs.String("out", "tunn-sign.key", "path to write the private key (base64 seed)")
	_ = fs.Parse(args)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		fail(err)
	}
	if err := os.WriteFile(*out, []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600); err != nil {
		fail(err)
	}
	fmt.Printf("wrote %s (0600)\n", *out)
	fmt.Printf("public key:     %s\n", base64.StdEncoding.EncodeToString(pub))
	fmt.Printf("\nbuild clients with:\n")
	fmt.Printf("  LDFLAGS=\"-s -w -X tunn.sh/internal/updatesig.BuildVersion=$UPDATE_VERSION -X tunn.sh/internal/updatesig.TrustedPubKeys=%s\" make dist\n",
		base64.StdEncoding.EncodeToString(pub))
}

// runSign signs each client binary, writing <binary>.sig. The monotonic version
// comes from --version, then UPDATE_VERSION, then the current UTC time as
// YYYYMMDDHHMMSS.
func runSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyFile := fs.String("key", os.Getenv("TUNN_SIGN_KEY_FILE"), "path to the base64 Ed25519 private key (or TUNN_SIGN_KEY_FILE)")
	dist := fs.String("dist", "", "directory of tunn-<os>-<arch> binaries to sign")
	version := fs.String("version", os.Getenv("UPDATE_VERSION"), "monotonic version (uint64); default is the current UTC YYYYMMDDHHMMSS")
	_ = fs.Parse(args)

	if *keyFile == "" {
		fmt.Fprintln(os.Stderr, "tunn-sign: no key (set --key or TUNN_SIGN_KEY_FILE)")
		os.Exit(2)
	}
	ver, err := resolveVersion(*version)
	if err != nil {
		fail(err)
	}
	priv, err := readKey(*keyFile)
	if err != nil {
		fail(err)
	}

	targets := fs.Args()
	if *dist != "" {
		entries, err := os.ReadDir(*dist)
		if err != nil {
			fail(err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if _, ok := updatesig.PlatformForBinary(e.Name()); ok {
				targets = append(targets, filepath.Join(*dist, e.Name()))
			}
		}
	}
	if len(targets) == 0 {
		fail(fmt.Errorf("no tunn-<os>-<arch> binaries to sign"))
	}

	for _, path := range targets {
		platform, ok := updatesig.PlatformForBinary(filepath.Base(path))
		if !ok {
			fail(fmt.Errorf("%s: not a tunn-<os>-<arch> binary", path))
		}
		sum, err := fileSHA256(path)
		if err != nil {
			fail(err)
		}
		sig, err := updatesig.Sign(priv, platform, sum, ver)
		if err != nil {
			fail(err)
		}
		b, err := sig.Marshal()
		if err != nil {
			fail(err)
		}
		if err := os.WriteFile(path+".sig", b, 0o644); err != nil {
			fail(err)
		}
		fmt.Printf("%s: version %d, sha256 %s\n", filepath.Base(path)+".sig", ver, sum)
	}
}

// resolveVersion parses the version override, defaulting to the current UTC
// time as YYYYMMDDHHMMSS (a monotonic-enough stamp for releases).
func resolveVersion(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = time.Now().UTC().Format("20060102150405")
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad version %q: %w", s, err)
	}
	return v, nil
}

// readKey reads a base64 Ed25519 seed (32 bytes) or full private key (64 bytes).
func readKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("key %s is not base64: %w", path, err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	default:
		return nil, fmt.Errorf("key %s has size %d, want %d (seed) or %d", path, len(raw), ed25519.SeedSize, ed25519.PrivateKeySize)
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "tunn-sign:", err)
	os.Exit(1)
}
