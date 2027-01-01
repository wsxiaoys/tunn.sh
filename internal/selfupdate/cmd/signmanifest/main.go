// Command signmanifest signs, generates unsigned local/dev, and verifies
// release manifest.json files for the five official Go tunn client binaries
// using an OpenSSH private key (such as ssh-mldsa44-ed25519).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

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
		releaseTS   = fs.Int64("release-ts", 0, "positive Unix timestamp (seconds) stamped into the release (defaults to now with --unsigned)")
		dir         = fs.String("dir", "", "directory containing the Go client release binaries")
		outPath     = fs.String("out", "", "output path for manifest.json")
		unsigned    = fs.Bool("unsigned", false, "write an unsigned manifest.json for local/dev packaging (mutually exclusive with --key and --verify)")
		verifyPath  = fs.String("verify", "", "path to an existing manifest.json to verify instead of signing")
		pubKeysPath = fs.String("pubkeys", "", "optional path to authorized_keys file for --verify (defaults to selfupdate.DefaultReleasePubKeys)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	if *unsigned {
		if visited["key"] {
			return errors.New("--unsigned cannot be combined with --key")
		}
		if visited["verify"] {
			return errors.New("--unsigned cannot be combined with --verify")
		}
		if visited["pubkeys"] {
			return errors.New("--unsigned cannot be combined with --pubkeys")
		}
		ts := *releaseTS
		if visited["release-ts"] {
			if ts <= 0 {
				return errors.New("--release-ts must be a positive Unix timestamp")
			}
		} else {
			ts = time.Now().Unix()
		}
		return writeUnsignedManifest(ts, *dir, *outPath)
	}

	if *verifyPath != "" {
		return verifyManifest(*verifyPath, *dir, *pubKeysPath)
	}
	return signManifest(*keyPath, *releaseTS, *dir, *outPath)
}

func hashReleaseClients(dir string, allowMissing bool) (map[string]string, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat dir: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}

	clients := make(map[string]string, len(releaseClients))
	for _, rc := range releaseClients {
		sum, err := selfupdate.FileSHA256(filepath.Join(dir, rc.filename))
		if err != nil {
			if allowMissing && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("hash %s: %w", rc.filename, err)
		}
		clients[rc.platform] = sum
	}
	if len(clients) == 0 {
		return nil, fmt.Errorf("no client binaries found in %s", dir)
	}
	return clients, nil
}

func writeManifestFile(outPath string, m selfupdate.Manifest) error {
	raw, err := json.MarshalIndent(m, "", "  ")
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

func writeUnsignedManifest(releaseTS int64, dir, outPath string) error {
	if releaseTS <= 0 {
		return errors.New("--release-ts must be a positive Unix timestamp")
	}
	if dir == "" {
		return errors.New("--dir is required")
	}
	if outPath == "" {
		return errors.New("--out is required")
	}

	clients, err := hashReleaseClients(dir, true)
	if err != nil {
		return err
	}
	m := selfupdate.Manifest{
		V:         selfupdate.ManifestVersion,
		ReleaseTS: releaseTS,
		Clients:   clients,
	}
	if _, err := selfupdate.CanonicalManifestPayload(m); err != nil {
		return err
	}
	return writeManifestFile(outPath, m)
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

	clients, err := hashReleaseClients(dir, false)
	if err != nil {
		return err
	}

	signed, err := selfupdate.SignManifest(selfupdate.Manifest{
		V:         selfupdate.ManifestVersion,
		ReleaseTS: releaseTS,
		Clients:   clients,
	}, signer)
	if err != nil {
		return err
	}
	return writeManifestFile(outPath, signed)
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
