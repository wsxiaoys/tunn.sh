// Command signmanifest signs, generates unsigned local/dev, and verifies
// release manifest.json (and with --ext, manifest-ext.json) files using an
// OpenSSH private key (such as ssh-mldsa44-ed25519).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		keyPath     = fs.String("key", "", "path to OpenSSH private key file used to sign manifest")
		releaseTS   = fs.Int64("release-ts", 0, "positive Unix timestamp (seconds) stamped into the release (defaults to now with --unsigned)")
		dir         = fs.String("dir", "", "directory containing release binaries")
		outPath     = fs.String("out", "", "output path for manifest.json (or manifest-ext.json with --ext)")
		unsigned    = fs.Bool("unsigned", false, "write an unsigned manifest for local/dev packaging (mutually exclusive with --key and --verify)")
		verifyPath  = fs.String("verify", "", "path to an existing manifest to verify instead of signing")
		pubKeysPath = fs.String("pubkeys", "", "optional path to authorized_keys file for --verify (defaults to selfupdate.DefaultReleasePubKeys)")
		extMode     = fs.Bool("ext", false, "operate on extension release manifest (manifest-ext.json) instead of core manifest.json")
		version     = fs.String("version", "", "optional SemVer version string stamped into extension manifest entries (with --ext)")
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
		if *extMode {
			return writeUnsignedExtManifest(ts, *dir, *outPath, strings.TrimSpace(*version))
		}
		return writeUnsignedManifest(ts, *dir, *outPath)
	}

	if *verifyPath != "" {
		if *extMode {
			return verifyExtManifest(*verifyPath, *dir, *pubKeysPath)
		}
		return verifyManifest(*verifyPath, *dir, *pubKeysPath)
	}
	if *extMode {
		return signExtManifest(*keyPath, *releaseTS, *dir, *outPath, strings.TrimSpace(*version))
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

func hashReleaseExtensions(dir, version string) (map[string]map[string]selfupdate.ExtArtifact, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat dir: %w", err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read dir: %w", err)
	}
	exts := make(map[string]map[string]selfupdate.ExtArtifact)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		extName, platform, ok := selfupdate.ParseExtArtifactFilename(e.Name())
		if !ok {
			continue
		}
		sum, err := selfupdate.FileSHA256(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("hash %s: %w", e.Name(), err)
		}
		if exts[extName] == nil {
			exts[extName] = make(map[string]selfupdate.ExtArtifact)
		}
		exts[extName][platform] = selfupdate.ExtArtifact{
			SHA256:   sum,
			Filename: e.Name(),
			Version:  version,
		}
	}
	if len(exts) == 0 {
		return nil, fmt.Errorf("no extension binaries found in %s", dir)
	}
	return exts, nil
}

func writeJSONFile(outPath string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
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
	return writeJSONFile(outPath, m)
}

func writeUnsignedExtManifest(releaseTS int64, dir, outPath, version string) error {
	if releaseTS <= 0 {
		return errors.New("--release-ts must be a positive Unix timestamp")
	}
	if dir == "" {
		return errors.New("--dir is required")
	}
	if outPath == "" {
		return errors.New("--out is required")
	}

	exts, err := hashReleaseExtensions(dir, version)
	if err != nil {
		return err
	}
	m := selfupdate.ExtManifest{
		V:          selfupdate.ExtManifestVersion,
		ReleaseTS:  releaseTS,
		Extensions: exts,
	}
	if _, err := selfupdate.CanonicalExtManifestPayload(m); err != nil {
		return err
	}
	return writeJSONFile(outPath, m)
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
	return writeJSONFile(outPath, signed)
}

func signExtManifest(keyPath string, releaseTS int64, dir, outPath, version string) error {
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

	exts, err := hashReleaseExtensions(dir, version)
	if err != nil {
		return err
	}

	signed, err := selfupdate.SignExtManifest(selfupdate.ExtManifest{
		V:          selfupdate.ExtManifestVersion,
		ReleaseTS:  releaseTS,
		Extensions: exts,
	}, signer)
	if err != nil {
		return err
	}
	return writeJSONFile(outPath, signed)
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

func verifyExtManifest(verifyPath, dir, pubKeysPath string) error {
	raw, err := os.ReadFile(verifyPath)
	if err != nil {
		return fmt.Errorf("read ext manifest: %w", err)
	}
	pubKeys := selfupdate.DefaultReleasePubKeys
	if pubKeysPath != "" {
		b, err := os.ReadFile(pubKeysPath)
		if err != nil {
			return fmt.Errorf("read pubkeys: %w", err)
		}
		pubKeys = string(b)
	}
	m, err := selfupdate.ParseAndVerifyExtManifest(raw, pubKeys)
	if err != nil {
		return err
	}
	if dir == "" {
		return nil
	}
	extNames := make([]string, 0, len(m.Extensions))
	for name := range m.Extensions {
		extNames = append(extNames, name)
	}
	slices.Sort(extNames)
	for _, name := range extNames {
		plats := m.Extensions[name]
		platKeys := make([]string, 0, len(plats))
		for p := range plats {
			platKeys = append(platKeys, p)
		}
		slices.Sort(platKeys)
		for _, p := range platKeys {
			art := plats[p]
			got, err := selfupdate.FileSHA256(filepath.Join(dir, art.Filename))
			if err != nil {
				return fmt.Errorf("hash %s: %w", art.Filename, err)
			}
			if got != art.SHA256 {
				return fmt.Errorf("sha256 mismatch for %s: disk=%s manifest=%s", art.Filename, got, art.SHA256)
			}
		}
	}
	return nil
}
