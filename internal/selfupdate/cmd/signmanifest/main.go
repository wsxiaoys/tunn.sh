// Command signmanifest signs and verifies release manifest.json files for the
// five official Go tunn client binaries using an OpenSSH private key (such as
// ssh-mldsa44-ed25519).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/selfupdate"
)

var releaseClients = []struct {
	platform string
	filename string
}{
	{"darwin/arm64", "tunn-darwin-arm64"},
	{"linux/amd64", "tunn-linux-amd64"},
	{"linux/arm64", "tunn-linux-arm64"},
	{"windows/amd64", "tunn-windows-amd64.exe"},
	{"windows/arm64", "tunn-windows-arm64.exe"},
}

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "signmanifest: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("signmanifest", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		keyPath     = fs.String("key", "", "path to OpenSSH private key file used to sign manifest.json")
		releaseTS   = fs.Int64("release-ts", 0, "positive Unix timestamp (seconds) stamped into the release")
		dir         = fs.String("dir", "", "directory containing the five Go client release binaries")
		outPath     = fs.String("out", "", "output path for signed manifest.json")
		verifyPath  = fs.String("verify", "", "path to an existing manifest.json to verify instead of signing")
		pubKeysPath = fs.String("pubkeys", "", "optional path to authorized_keys file for --verify (defaults to selfupdate.DefaultReleasePubKeys)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	if *verifyPath != "" {
		return verifyManifest(*verifyPath, *dir, *pubKeysPath)
	}
	return signManifest(*keyPath, *releaseTS, *dir, *outPath)
}

func signManifest(keyPath string, releaseTS int64, dir, outPath string) error {
	if keyPath == "" {
		return errors.New("--key is required")
	}
	if releaseTS <= 0 {
		return errors.New("--release-ts must be a positive Unix timestamp")
	}
	if dir == "" {
		return errors.New("--dir is required")
	}
	if outPath == "" {
		return errors.New("--out is required")
	}

	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("read key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(keyPEM)
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}

	clients := make(map[string]string, len(releaseClients))
	for _, rc := range releaseClients {
		sum, err := selfupdate.FileSHA256(filepath.Join(dir, rc.filename))
		if err != nil {
			return fmt.Errorf("hash %s: %w", rc.filename, err)
		}
		clients[rc.platform] = sum
	}

	signed, err := selfupdate.SignManifest(selfupdate.Manifest{
		V:         selfupdate.ManifestVersion,
		ReleaseTS: releaseTS,
		Clients:   clients,
	}, signer)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(signed, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".manifest.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, outPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func verifyManifest(verifyPath, dir, pubKeysPath string) error {
	raw, err := os.ReadFile(verifyPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	pubKeys := selfupdate.DefaultReleasePubKeys
	if pubKeysPath != "" {
		b, err := os.ReadFile(pubKeysPath)
		if err != nil {
			return fmt.Errorf("read pubkeys: %w", err)
		}
		pubKeys = string(b)
	}
	m, err := selfupdate.ParseAndVerifyManifest(raw, pubKeys)
	if err != nil {
		return err
	}
	if len(m.Clients) != len(releaseClients) {
		return fmt.Errorf("manifest lists %d clients, want %d", len(m.Clients), len(releaseClients))
	}
	for _, rc := range releaseClients {
		want, ok := m.Clients[rc.platform]
		if !ok {
			return fmt.Errorf("manifest missing platform %q", rc.platform)
		}
		if dir != "" {
			got, err := selfupdate.FileSHA256(filepath.Join(dir, rc.filename))
			if err != nil {
				return fmt.Errorf("hash %s: %w", rc.filename, err)
			}
			if got != want {
				return fmt.Errorf("sha256 mismatch for %s: disk=%s manifest=%s", rc.filename, got, want)
			}
		}
	}
	return nil
}
