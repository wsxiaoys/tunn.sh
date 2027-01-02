package selfupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseExtArtifactFilename(t *testing.T) {
	t.Parallel()

	good := []struct {
		file     string
		wantName string
		wantPlat string
	}{
		{"tunn-app-linux-amd64", "app", "linux/amd64"},
		{"tunn-app-darwin-arm64", "app", "darwin/arm64"},
		{"tunn-app-windows-amd64.exe", "app", "windows/amd64"},
		{"tunn-app-windows-arm64.exe", "app", "windows/arm64"},
		{"tunn-my-ext-linux-arm64", "my-ext", "linux/arm64"},
		{"tunn-chat-v2-windows-amd64.exe", "chat-v2", "windows/amd64"},
	}
	for _, tc := range good {
		name, plat, ok := ParseExtArtifactFilename(tc.file)
		if !ok || name != tc.wantName || plat != tc.wantPlat {
			t.Errorf("ParseExtArtifactFilename(%q) = (%q, %q, %v), want (%q, %q, true)",
				tc.file, name, plat, ok, tc.wantName, tc.wantPlat)
		}
	}

	bad := []string{
		"tunn-linux-amd64",
		"tunn-darwin-arm64",
		"tunn-windows-amd64.exe",
		"tunn.sh-linux-amd64",
		"tunn-app-linux-amd64.exe",
		"tunn-app-windows-amd64",
		"tunn-App-linux-amd64",
		"tunn--linux-amd64",
		"tunn-app-freebsd-amd64",
		"tunn-app-linux-386",
		"manifest-ext.json",
	}
	for _, f := range bad {
		if name, plat, ok := ParseExtArtifactFilename(f); ok {
			t.Errorf("ParseExtArtifactFilename(%q) = (%q, %q, true), want false", f, name, plat)
		}
	}
}

func TestExtManifestSignVerifyAndDomainSeparation(t *testing.T) {
	t.Parallel()
	signer, pubKey := genPQSigner(t)
	_, otherPubKey := genPQSigner(t)

	s1 := strings.Repeat("a", 64)
	s2 := strings.Repeat("b", 64)
	m := ExtManifest{
		V:         ExtManifestVersion,
		ReleaseTS: 1767150000,
		Extensions: map[string]map[string]ExtArtifact{
			"app": {
				"linux/amd64":   {SHA256: s1, Filename: "tunn-app-linux-amd64", Version: "0.2.0"},
				"windows/amd64": {SHA256: s2, Filename: "tunn-app-windows-amd64.exe"},
			},
		},
	}

	signed, err := SignExtManifest(m, signer)
	if err != nil {
		t.Fatalf("SignExtManifest: %v", err)
	}
	raw, err := json.Marshal(signed)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	got, err := ParseAndVerifyExtManifest(raw, pubKey)
	if err != nil {
		t.Fatalf("ParseAndVerifyExtManifest: %v", err)
	}
	if got.Extensions["app"]["linux/amd64"].SHA256 != s1 || got.Extensions["app"]["linux/amd64"].Version != "0.2.0" {
		t.Fatalf("verified manifest mismatch: %+v", got)
	}

	// Wrong pubkey must fail.
	if _, err := ParseAndVerifyExtManifest(raw, otherPubKey); err == nil {
		t.Fatal("expected failure with wrong public key")
	}

	// Tampering with SHA, filename, or version must fail signature check.
	tampered := signed
	tampered.Extensions = map[string]map[string]ExtArtifact{
		"app": {
			"linux/amd64":   {SHA256: s1, Filename: "tunn-app-linux-amd64", Version: "0.2.1"},
			"windows/amd64": {SHA256: s2, Filename: "tunn-app-windows-amd64.exe"},
		},
	}
	tamperedRaw, _ := json.Marshal(tampered)
	if _, err := ParseAndVerifyExtManifest(tamperedRaw, pubKey); err == nil {
		t.Fatal("expected failure after tampering version")
	}

	// Core v1 manifest.json must remain untouched and incompatible with ext manifest parser.
	coreSigned, err := SignManifest(Manifest{
		V:         ManifestVersion,
		ReleaseTS: 1767150000,
		Clients:   map[string]string{"linux/amd64": s1},
	}, signer)
	if err != nil {
		t.Fatalf("SignManifest: %v", err)
	}
	coreRaw, _ := json.Marshal(coreSigned)
	if _, err := ParseAndVerifyManifest(coreRaw, pubKey); err != nil {
		t.Fatalf("core v1 ParseAndVerifyManifest broken: %v", err)
	}
	if _, err := ParseAndVerifyExtManifest(coreRaw, pubKey); err == nil {
		t.Fatal("core manifest.json must not verify as manifest-ext.json")
	}
	if _, err := ParseAndVerifyManifest(raw, pubKey); err == nil {
		t.Fatal("manifest-ext.json must not verify as core manifest.json")
	}
}

func TestDownloadExtSignedManifestAndBeforeReplaceOrder(t *testing.T) {
	signer, pubKey := genPQSigner(t)
	payload := []byte("#!/bin/sh\necho tunn-app v2\n")
	wantSHA := shaOf(payload)
	platform := runtime.GOOS + "/" + runtime.GOARCH
	fn, ok := ExtArtifactFilename("app", platform)
	if !ok {
		t.Skipf("unsupported platform %s", platform)
	}

	signed, err := SignExtManifest(ExtManifest{
		V:         ExtManifestVersion,
		ReleaseTS: 1767150001,
		Extensions: map[string]map[string]ExtArtifact{
			"app": {
				platform: {SHA256: wantSHA, Filename: fn},
			},
		},
	}, signer)
	if err != nil {
		t.Fatalf("SignExtManifest: %v", err)
	}
	manifestBytes, _ := json.Marshal(signed)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/prod/" + ExtManifestFilename:
			_, _ = w.Write(manifestBytes)
		case "/releases/prod/" + fn:
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origPrefix := AllowedURLPrefix
	AllowedURLPrefix = srv.URL + "/releases/"
	t.Cleanup(func() { AllowedURLPrefix = origPrefix })

	cache := t.TempDir()
	dst := filepath.Join(cache, ExtBinaryName("app"))
	if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	var order []string
	var logBuf bytes.Buffer
	err = DownloadExt(context.Background(), ExtDownloadConfig{
		Name:           "app",
		URL:            srv.URL + "/releases/prod/" + fn,
		HTTPClient:     srv.Client(),
		CacheDir:       cache,
		Platform:       platform,
		ReleasePubKeys: ptrString(pubKey),
		Log:            &logBuf,
		Preflight: func(_ context.Context, path string) error {
			order = append(order, "preflight")
			if _, err := os.Stat(path); err != nil {
				return err
			}
			return nil
		},
		BeforeReplace: func(_ context.Context) error {
			order = append(order, "before_replace")
			// Old binary must still be intact before Replace runs.
			b, err := os.ReadFile(dst)
			if err != nil || string(b) != "old-binary" {
				return errors.New("dst modified before BeforeReplace")
			}
			return nil
		},
		Replace: func(src, target string) error {
			order = append(order, "replace")
			return ReplaceFile(src, target)
		},
	})
	if err != nil {
		t.Fatalf("DownloadExt: %v", err)
	}

	if got := strings.Join(order, ","); got != "preflight,before_replace,replace" {
		t.Fatalf("call order = %q, want preflight,before_replace,replace", got)
	}
	gotBytes, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("dst bytes = %q, want %q", gotBytes, payload)
	}
	if !strings.Contains(logBuf.String(), "verified manifest-ext.json") {
		t.Errorf("log = %q, want verified manifest-ext.json", logBuf.String())
	}
}

func TestDownloadExtSSHFallbackAndChecksumFailurePreservesExisting(t *testing.T) {
	origPrefix := AllowedURLPrefix
	AllowedURLPrefix = ""
	t.Cleanup(func() { AllowedURLPrefix = origPrefix })

	cache := t.TempDir()
	dst := filepath.Join(cache, ExtBinaryName("my-ext"))
	if err := os.WriteFile(dst, []byte("keep-me"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Bad checksum must not invoke BeforeReplace or overwrite dst.
	beforeCalled := false
	err := DownloadExt(context.Background(), ExtDownloadConfig{
		Name:           "my-ext",
		CacheDir:       cache,
		WantSHA:        strings.Repeat("f", 64),
		ReleasePubKeys: ptrString(""),
		DownloadStream: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("corrupt")), nil
		},
		Preflight: func(context.Context, string) error { return nil },
		BeforeReplace: func(context.Context) error {
			beforeCalled = true
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("DownloadExt bad sha err = %v, want checksum mismatch", err)
	}
	if beforeCalled {
		t.Fatal("BeforeReplace must not run when checksum fails")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "keep-me" {
		t.Fatalf("dst = %q, want keep-me preserved", got)
	}

	// Valid stream succeeds.
	goodPayload := []byte("new-ext-bytes")
	err = DownloadExt(context.Background(), ExtDownloadConfig{
		Name:           "my-ext",
		CacheDir:       cache,
		WantSHA:        shaOf(goodPayload),
		ReleasePubKeys: ptrString(""),
		DownloadStream: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(goodPayload)), nil
		},
		Preflight: func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatalf("DownloadExt SSH stream: %v", err)
	}
	got, _ = os.ReadFile(dst)
	if !bytes.Equal(got, goodPayload) {
		t.Fatalf("dst = %q, want %q", got, goodPayload)
	}
}
