package selfupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

func genPQSigner(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	priv, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatalf("GenerateCompositeKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

func ptrInt64(v int64) *int64    { return &v }
func ptrString(v string) *string { return &v }

func TestDefaultReleasePubKeys(t *testing.T) {
	t.Parallel()
	if ReleasePubKeys != DefaultReleasePubKeys {
		t.Fatalf("ReleasePubKeys != DefaultReleasePubKeys by default")
	}
	keys, err := parseReleasePubKeys(DefaultReleasePubKeys)
	if err != nil {
		t.Fatalf("parseReleasePubKeys(DefaultReleasePubKeys): %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("len(DefaultReleasePubKeys) = %d, want 2", len(keys))
	}
	wantFPs := []string{
		"SHA256:XIll5yVVuuub90448yIRGtu7oP1C9bbjWSl9QUB2Vn0",
		"SHA256:JDVvsHjdDFo1XywDKzrR3ph651xbVOXRcVGZuQc+zJA",
	}
	for i, k := range keys {
		if k.Type() != ssh.KeyAlgoMLDSA44Ed25519 {
			t.Errorf("key[%d].Type() = %q, want %q", i, k.Type(), ssh.KeyAlgoMLDSA44Ed25519)
		}
		if got := ssh.FingerprintSHA256(k); got != wantFPs[i] {
			t.Errorf("key[%d] fingerprint = %q, want %q", i, got, wantFPs[i])
		}
	}
}

func TestCanonicalManifestPayload(t *testing.T) {
	t.Parallel()
	s1 := strings.Repeat("a", 64)
	s2 := strings.Repeat("b", 64)
	s3 := strings.Repeat("c", 64)
	s4 := strings.Repeat("d", 64)
	m := Manifest{
		V:         ManifestVersion,
		ReleaseTS: 1767150000,
		Clients: map[string]string{
			"windows/amd64": s2,
			"darwin/arm64":  s1,
		},
	}
	got, err := CanonicalManifestPayload(m)
	if err != nil {
		t.Fatalf("CanonicalManifestPayload (clients only): %v", err)
	}
	want := "tunn-release-v2\nrelease_ts=1767150000\nclient:darwin/arm64=" + s1 + "\nclient:windows/amd64=" + s2 + "\n"
	if string(got) != want {
		t.Fatalf("CanonicalManifestPayload =\n%q\nwant:\n%q", string(got), want)
	}

	mWithExt := Manifest{
		V:         ManifestVersion,
		ReleaseTS: 1767150000,
		Clients: map[string]string{
			"windows/amd64": s2,
			"darwin/arm64":  s1,
		},
		Extensions: map[string]map[string]string{
			"chat": {"linux/amd64": s4},
			"app":  {"windows/amd64": s3, "darwin/arm64": s1},
		},
	}
	gotExt, err := CanonicalManifestPayload(mWithExt)
	if err != nil {
		t.Fatalf("CanonicalManifestPayload (with extensions): %v", err)
	}
	wantExt := "tunn-release-v2\nrelease_ts=1767150000\n" +
		"client:darwin/arm64=" + s1 + "\n" +
		"client:windows/amd64=" + s2 + "\n" +
		"ext:app:darwin/arm64=" + s1 + "\n" +
		"ext:app:windows/amd64=" + s3 + "\n" +
		"ext:chat:linux/amd64=" + s4 + "\n"
	if string(gotExt) != wantExt {
		t.Fatalf("CanonicalManifestPayload(with ext) =\n%q\nwant:\n%q", string(gotExt), wantExt)
	}

	invalid := []struct {
		name string
		m    Manifest
	}{
		{"legacy_v1_rejected", Manifest{V: 1, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}}},
		{"wrong_version", Manifest{V: 3, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}}},
		{"zero_ts", Manifest{V: 2, ReleaseTS: 0, Clients: map[string]string{"linux/amd64": s1}}},
		{"negative_ts", Manifest{V: 2, ReleaseTS: -5, Clients: map[string]string{"linux/amd64": s1}}},
		{"empty_clients", Manifest{V: 2, ReleaseTS: 1}},
		{"bad_platform_no_slash", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux": s1}}},
		{"bad_platform_newline", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64\nevil": s1}}},
		{"bad_platform_equals", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64=x": s1}}},
		{"bad_sha_short", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": "abcd"}}},
		{"bad_sha_upper", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": strings.Repeat("A", 64)}}},
		{"bad_ext_name_upper", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}, Extensions: map[string]map[string]string{"App": {"linux/amd64": s1}}}},
		{"bad_ext_name_dash", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}, Extensions: map[string]map[string]string{"-app": {"linux/amd64": s1}}}},
		{"empty_ext_platforms", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}, Extensions: map[string]map[string]string{"app": {}}}},
		{"bad_ext_platform", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}, Extensions: map[string]map[string]string{"app": {"linux": s1}}}},
		{"bad_ext_sha", Manifest{V: 2, ReleaseTS: 1, Clients: map[string]string{"linux/amd64": s1}, Extensions: map[string]map[string]string{"app": {"linux/amd64": "not-hex"}}}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CanonicalManifestPayload(tc.m); err == nil {
				t.Errorf("CanonicalManifestPayload(%s) = nil, want error", tc.name)
			}
		})
	}
}

func TestManifestURLFor(t *testing.T) {
	t.Run("default_prefix", func(t *testing.T) {
		got, err := ManifestURLFor(DefaultAllowedURLPrefix + "prod/tunn-linux-amd64")
		if err != nil {
			t.Fatalf("ManifestURLFor: %v", err)
		}
		want := DefaultAllowedURLPrefix + "prod/manifest.json"
		if got != want {
			t.Fatalf("ManifestURLFor = %q, want %q", got, want)
		}
	})

	t.Run("invalid_rejected", func(t *testing.T) {
		for _, u := range []string{
			"",
			"https://evil.example.com/prod/tunn-linux-amd64",
			DefaultAllowedURLPrefix + "prod/tunn-linux-amd64?x=1",
			DefaultAllowedURLPrefix + "prod/tunn-linux-amd64#frag",
			DefaultAllowedURLPrefix + "../evil/tunn-linux-amd64",
			DefaultAllowedURLPrefix + "prod/",
		} {
			if _, err := ManifestURLFor(u); err == nil {
				t.Errorf("ManifestURLFor(%q) = nil, want error", u)
			}
		}
	})
}

func TestParseAndVerifyManifest(t *testing.T) {
	t.Parallel()
	primary, primaryPub := genPQSigner(t)
	backup, backupPub := genPQSigner(t)
	untrusted, _ := genPQSigner(t)

	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	edPub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(edSigner.PublicKey())))

	base := Manifest{
		V:         ManifestVersion,
		ReleaseTS: 1767150000,
		Clients: map[string]string{
			"linux/amd64":  strings.Repeat("a", 64),
			"darwin/arm64": strings.Repeat("b", 64),
		},
	}

	signedPrimary, err := SignManifest(base, primary)
	if err != nil {
		t.Fatalf("SignManifest(primary): %v", err)
	}
	rawPrimary, err := json.Marshal(signedPrimary)
	if err != nil {
		t.Fatal(err)
	}

	signedBackup, err := SignManifest(base, backup)
	if err != nil {
		t.Fatalf("SignManifest(backup): %v", err)
	}
	rawBackup, err := json.Marshal(signedBackup)
	if err != nil {
		t.Fatal(err)
	}

	bothNewline := primaryPub + "\n" + backupPub
	bothComma := primaryPub + "," + backupPub

	if _, err := ParseAndVerifyManifest(rawPrimary, bothNewline); err != nil {
		t.Fatalf("verify primary (newline): %v", err)
	}
	if _, err := ParseAndVerifyManifest(rawBackup, bothNewline); err != nil {
		t.Fatalf("verify backup (newline): %v", err)
	}
	if _, err := ParseAndVerifyManifest(rawBackup, bothComma); err != nil {
		t.Fatalf("verify backup (comma): %v", err)
	}

	// Algorithm agility: ed25519 key also works through the exact same verifier.
	signedEd, err := SignManifest(base, edSigner)
	if err != nil {
		t.Fatalf("SignManifest(ed25519): %v", err)
	}
	rawEd, _ := json.Marshal(signedEd)
	if _, err := ParseAndVerifyManifest(rawEd, edPub); err != nil {
		t.Fatalf("verify ed25519: %v", err)
	}

	// Tampered sha256 fails.
	tamperedSHA := signedPrimary
	tamperedSHA.Clients = map[string]string{
		"linux/amd64":  strings.Repeat("f", 64),
		"darwin/arm64": strings.Repeat("b", 64),
	}
	rawTamperedSHA, _ := json.Marshal(tamperedSHA)
	if _, err := ParseAndVerifyManifest(rawTamperedSHA, bothNewline); err == nil {
		t.Error("accepted manifest with tampered sha256")
	}

	// Tampered release_ts fails.
	tamperedTS := signedPrimary
	tamperedTS.ReleaseTS++
	rawTamperedTS, _ := json.Marshal(tamperedTS)
	if _, err := ParseAndVerifyManifest(rawTamperedTS, bothNewline); err == nil {
		t.Error("accepted manifest with tampered release_ts")
	}

	// Untrusted signer fails.
	signedUntrusted, err := SignManifest(base, untrusted)
	if err != nil {
		t.Fatal(err)
	}
	rawUntrusted, _ := json.Marshal(signedUntrusted)
	if _, err := ParseAndVerifyManifest(rawUntrusted, bothNewline); err == nil {
		t.Error("accepted manifest signed by untrusted key")
	}

	// Missing sig fails.
	noSig := signedPrimary
	noSig.Sig = ""
	rawNoSig, _ := json.Marshal(noSig)
	if _, err := ParseAndVerifyManifest(rawNoSig, bothNewline); err == nil {
		t.Error("accepted manifest with empty signature")
	}

	// Trailing garbage in signature fails.
	origSigBytes, _ := base64.StdEncoding.DecodeString(signedPrimary.Sig)
	trailingSig := signedPrimary
	trailingSig.Sig = base64.StdEncoding.EncodeToString(append(origSigBytes, 0x01, 0x02))
	rawTrailingSig, _ := json.Marshal(trailingSig)
	if _, err := ParseAndVerifyManifest(rawTrailingSig, bothNewline); err == nil {
		t.Error("accepted manifest signature with trailing garbage")
	}

	// Invalid pubkey config fails closed.
	for _, badKeys := range []string{"", "   \n ", "not-a-valid-key", primaryPub + "\nnot-a-valid-key"} {
		if _, err := ParseAndVerifyManifest(rawPrimary, badKeys); err == nil {
			t.Errorf("accepted manifest with bad pubkeys %q", badKeys)
		}
	}

	// Malformed JSON fails.
	if _, err := ParseAndVerifyManifest([]byte("{bad json"), bothNewline); err == nil {
		t.Error("accepted malformed JSON")
	}
}

func TestDownloadManifestVerification(t *testing.T) {
	primary, primaryPub := genPQSigner(t)
	backup, backupPub := genPQSigner(t)
	untrusted, _ := genPQSigner(t)
	trustedKeys := primaryPub + "\n" + backupPub

	payload := []byte("verified-client-binary-v2")
	payloadSHA := shaOf(payload)
	platform := runtime.GOOS + "/" + runtime.GOARCH

	signFor := func(t *testing.T, signer ssh.Signer, ts int64, clients map[string]string) []byte {
		t.Helper()
		m, err := SignManifest(Manifest{
			V:         ManifestVersion,
			ReleaseTS: ts,
			Clients:   clients,
		}, signer)
		if err != nil {
			t.Fatalf("SignManifest: %v", err)
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("primary_key_valid_upgrade", func(t *testing.T) {
		var binaryHits, preflightCalls atomic.Int32
		manifestRaw := signFor(t, primary, 2000, map[string]string{platform: payloadSHA})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				binaryHits.Add(1)
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		dir := t.TempDir()
		bin := filepath.Join(dir, BinaryName())
		if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         dir,
			WantSHA:          payloadSHA,
			Platform:         platform,
			CurrentBuildTime: ptrInt64(1000),
			ReleasePubKeys:   ptrString(trustedKeys),
			Preflight: func(context.Context, string) error {
				preflightCalls.Add(1)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Download(primary) = %v, want nil", err)
		}
		if binaryHits.Load() != 1 || preflightCalls.Load() != 1 {
			t.Fatalf("binaryHits=%d preflightCalls=%d, want 1/1", binaryHits.Load(), preflightCalls.Load())
		}
		got, _ := os.ReadFile(bin)
		if string(got) != string(payload) {
			t.Fatalf("bin = %q, want %q", got, payload)
		}
		assertNoTempLeft(t, dir)
	})

	t.Run("equal_timestamp_allowed", func(t *testing.T) {
		manifestRaw := signFor(t, primary, 2000, map[string]string{platform: payloadSHA})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         dir,
			WantSHA:          payloadSHA,
			CurrentBuildTime: ptrInt64(2000),
			ReleasePubKeys:   ptrString(trustedKeys),
			Preflight:        func(context.Context, string) error { return nil },
		})
		if err != nil {
			t.Fatalf("Download(equal ts) = %v, want nil", err)
		}
	})

	t.Run("backup_key_rotation_succeeds", func(t *testing.T) {
		manifestRaw := signFor(t, backup, 3000, map[string]string{platform: payloadSHA})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         dir,
			WantSHA:          payloadSHA,
			CurrentBuildTime: ptrInt64(2000),
			ReleasePubKeys:   ptrString(trustedKeys),
			Preflight:        func(context.Context, string) error { return nil },
		})
		if err != nil {
			t.Fatalf("Download(backup key) = %v, want nil", err)
		}
	})

	t.Run("zero_build_time_skips_floor_but_still_verifies_sig", func(t *testing.T) {
		validManifest := signFor(t, primary, 10, map[string]string{platform: payloadSHA})
		badManifest := signFor(t, untrusted, 10, map[string]string{platform: payloadSHA})
		var serveBad atomic.Bool
		var binaryHits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				if serveBad.Load() {
					_, _ = w.Write(badManifest)
				} else {
					_, _ = w.Write(validManifest)
				}
			case "/prod/tunn-bin":
				binaryHits.Add(1)
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		// Untrusted signature still rejected when CurrentBuildTime == 0.
		serveBad.Store(true)
		dir := t.TempDir()
		if err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         dir,
			WantSHA:          payloadSHA,
			CurrentBuildTime: ptrInt64(0),
			ReleasePubKeys:   ptrString(trustedKeys),
			Preflight:        func(context.Context, string) error { return nil },
		}); err == nil {
			t.Fatal("Download accepted forged signature when CurrentBuildTime == 0")
		}
		if binaryHits.Load() != 0 {
			t.Fatalf("binaryHits = %d on forged manifest, want 0", binaryHits.Load())
		}

		// Valid signature succeeds when CurrentBuildTime == 0.
		serveBad.Store(false)
		if err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         dir,
			WantSHA:          payloadSHA,
			CurrentBuildTime: ptrInt64(0),
			ReleasePubKeys:   ptrString(trustedKeys),
			Preflight:        func(context.Context, string) error { return nil },
		}); err != nil {
			t.Fatalf("Download(valid sig, buildTime=0) = %v, want nil", err)
		}
		if binaryHits.Load() != 1 {
			t.Fatalf("binaryHits = %d, want 1", binaryHits.Load())
		}
	})

	t.Run("adversarial_failures_block_before_binary_fetch", func(t *testing.T) {
		goodManifest := signFor(t, primary, 1500, map[string]string{platform: payloadSHA})
		wrongPlatformManifest := signFor(t, primary, 2500, map[string]string{"plan9/amd64": payloadSHA})
		wrongSHAManifest := signFor(t, primary, 2500, map[string]string{platform: strings.Repeat("e", 64)})
		untrustedManifest := signFor(t, untrusted, 2500, map[string]string{platform: payloadSHA})

		var corrupted Manifest
		_ = json.Unmarshal(goodManifest, &corrupted)
		corrupted.ReleaseTS = 2500 // mutates signed payload without re-signing
		corruptedSigManifest, _ := json.Marshal(corrupted)

		missingSig := corrupted
		missingSig.Sig = ""
		missingSigManifest, _ := json.Marshal(missingSig)

		cases := []struct {
			name         string
			status       int
			manifestBody []byte
			buildTime    int64
			wantSub      string
		}{
			{
				name:         "rollback_rejected",
				status:       http.StatusOK,
				manifestBody: goodManifest,
				buildTime:    2000,
				wantSub:      "refusing rollback",
			},
			{
				name:         "wrong_platform",
				status:       http.StatusOK,
				manifestBody: wrongPlatformManifest,
				buildTime:    1000,
				wantSub:      "missing platform",
			},
			{
				name:         "sha256_mismatch",
				status:       http.StatusOK,
				manifestBody: wrongSHAManifest,
				buildTime:    1000,
				wantSub:      "sha256 mismatch",
			},
			{
				name:         "untrusted_key",
				status:       http.StatusOK,
				manifestBody: untrustedManifest,
				buildTime:    1000,
				wantSub:      "signature verification failed",
			},
			{
				name:         "corrupted_sig",
				status:       http.StatusOK,
				manifestBody: corruptedSigManifest,
				buildTime:    1000,
				wantSub:      "signature verification failed",
			},
			{
				name:         "missing_sig",
				status:       http.StatusOK,
				manifestBody: missingSigManifest,
				buildTime:    1000,
				wantSub:      "missing signature",
			},
			{
				name:         "missing_manifest_404",
				status:       http.StatusNotFound,
				manifestBody: []byte("not found"),
				buildTime:    1000,
				wantSub:      "404",
			},
			{
				name:         "malformed_json",
				status:       http.StatusOK,
				manifestBody: []byte("{not-json"),
				buildTime:    1000,
				wantSub:      "parse manifest",
			},
			{
				name:         "oversized_manifest",
				status:       http.StatusOK,
				manifestBody: make([]byte, maxManifestBytes+10),
				buildTime:    1000,
				wantSub:      "exceeds",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var binaryHits, preflightCalls atomic.Int32
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/prod/manifest.json":
						w.WriteHeader(tc.status)
						_, _ = w.Write(tc.manifestBody)
					case "/prod/tunn-bin":
						binaryHits.Add(1)
						_, _ = w.Write(payload)
					default:
						http.NotFound(w, r)
					}
				}))
				defer ts.Close()
				withAllowedURLPrefix(t, ts.URL+"/")

				dir := t.TempDir()
				bin := filepath.Join(dir, BinaryName())
				if err := os.WriteFile(bin, []byte("KEEP-OLD"), 0o755); err != nil {
					t.Fatal(err)
				}
				err := Download(context.Background(), DownloadConfig{
					URL:              ts.URL + "/prod/tunn-bin",
					CacheDir:         dir,
					WantSHA:          payloadSHA,
					Platform:         platform,
					CurrentBuildTime: ptrInt64(tc.buildTime),
					ReleasePubKeys:   ptrString(trustedKeys),
					Preflight: func(context.Context, string) error {
						preflightCalls.Add(1)
						return nil
					},
				})
				if err == nil {
					t.Fatalf("Download(%s) = nil, want error", tc.name)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Errorf("Download(%s) err = %q, want substring %q", tc.name, err.Error(), tc.wantSub)
				}
				if binaryHits.Load() != 0 {
					t.Errorf("Download(%s) fetched binary %d times, want 0", tc.name, binaryHits.Load())
				}
				if preflightCalls.Load() != 0 {
					t.Errorf("Download(%s) ran Preflight %d times, want 0", tc.name, preflightCalls.Load())
				}
				if got, _ := os.ReadFile(bin); string(got) != "KEEP-OLD" {
					t.Errorf("existing binary modified: got %q, want KEEP-OLD", got)
				}
				assertNoTempLeft(t, dir)
			})
		}
	})

	t.Run("tampered_binary_bytes_still_rejected_after_valid_manifest", func(t *testing.T) {
		var preflightCalls atomic.Int32
		manifestRaw := signFor(t, primary, 2500, map[string]string{platform: payloadSHA})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				_, _ = w.Write([]byte("evil-tampered-binary"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         dir,
			WantSHA:          payloadSHA,
			CurrentBuildTime: ptrInt64(1000),
			ReleasePubKeys:   ptrString(trustedKeys),
			Preflight: func(context.Context, string) error {
				preflightCalls.Add(1)
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("Download(tampered binary) err = %v, want checksum mismatch", err)
		}
		if preflightCalls.Load() != 0 {
			t.Fatalf("Preflight ran %d times on tampered binary, want 0", preflightCalls.Load())
		}
		assertNoTempLeft(t, dir)
	})

	t.Run("refuses_stream_fallback_when_pubkeys_set", func(t *testing.T) {
		withAllowedURLPrefix(t, "")
		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			DownloadStream: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("nope\n")), nil
			},
			CacheDir:       dir,
			WantSHA:        shaOf([]byte("nope\n")),
			ReleasePubKeys: ptrString(trustedKeys),
		})
		if err == nil || !strings.Contains(err.Error(), "refusing unsigned download") {
			t.Fatalf("Download(stream with pubkeys) err = %v, want unsigned refusal", err)
		}
		assertNoTempLeft(t, dir)
	})

	t.Run("empty_pubkeys_disables_manifest_verification", func(t *testing.T) {
		var manifestHits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/prod/manifest.json" {
				manifestHits.Add(1)
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(payload)
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		dir := t.TempDir()
		err := Download(context.Background(), DownloadConfig{
			URL:            ts.URL + "/prod/tunn-bin",
			CacheDir:       dir,
			WantSHA:        payloadSHA,
			ReleasePubKeys: ptrString(""),
			Preflight:      func(context.Context, string) error { return nil },
		})
		if err != nil {
			t.Fatalf("Download(disabled pubkeys) = %v, want nil", err)
		}
		if manifestHits.Load() != 0 {
			t.Fatalf("manifestHits = %d when ReleasePubKeys is empty, want 0", manifestHits.Load())
		}
	})
}

func TestDownloadManifestVerificationLog(t *testing.T) {
	pqSigner, pqPub := genPQSigner(t)
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	edPub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(edSigner.PublicKey())))

	payload := []byte("verified-client-binary-log-test")
	payloadSHA := shaOf(payload)
	platform := runtime.GOOS + "/" + runtime.GOARCH

	signFor := func(t *testing.T, signer ssh.Signer, ts int64) []byte {
		t.Helper()
		m, err := SignManifest(Manifest{
			V:         ManifestVersion,
			ReleaseTS: ts,
			Clients:   map[string]string{platform: payloadSHA},
		}, signer)
		if err != nil {
			t.Fatalf("SignManifest: %v", err)
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("logs_pq_manifest_and_sha256", func(t *testing.T) {
		manifestRaw := signFor(t, pqSigner, 1767150000)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		var logBuf bytes.Buffer
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         t.TempDir(),
			WantSHA:          payloadSHA,
			Platform:         platform,
			CurrentBuildTime: ptrInt64(1000),
			ReleasePubKeys:   ptrString(pqPub),
			Preflight:        func(context.Context, string) error { return nil },
			Log:              &logBuf,
		})
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		want := "tunn.sh: verified manifest.json (ssh-mldsa44-ed25519, release_ts 1767150000) and sha256 " + payloadSHA[:12] + "…\n"
		if logBuf.String() != want {
			t.Fatalf("Log =\n%q\nwant:\n%q", logBuf.String(), want)
		}
	})

	t.Run("logs_ed25519_key_algo", func(t *testing.T) {
		manifestRaw := signFor(t, edSigner, 2000)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				_, _ = w.Write(payload)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		var logBuf bytes.Buffer
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         t.TempDir(),
			WantSHA:          payloadSHA,
			Platform:         platform,
			CurrentBuildTime: ptrInt64(1000),
			ReleasePubKeys:   ptrString(pqPub + "\n" + edPub),
			Preflight:        func(context.Context, string) error { return nil },
			Log:              &logBuf,
		})
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		want := "tunn.sh: verified manifest.json (ssh-ed25519, release_ts 2000) and sha256 " + payloadSHA[:12] + "…\n"
		if logBuf.String() != want {
			t.Fatalf("Log =\n%q\nwant:\n%q", logBuf.String(), want)
		}
	})

	t.Run("no_log_on_binary_sha_mismatch", func(t *testing.T) {
		manifestRaw := signFor(t, pqSigner, 2000)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prod/manifest.json":
				_, _ = w.Write(manifestRaw)
			case "/prod/tunn-bin":
				_, _ = w.Write([]byte("tampered-binary"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		var logBuf bytes.Buffer
		err := Download(context.Background(), DownloadConfig{
			URL:              ts.URL + "/prod/tunn-bin",
			CacheDir:         t.TempDir(),
			WantSHA:          payloadSHA,
			Platform:         platform,
			CurrentBuildTime: ptrInt64(1000),
			ReleasePubKeys:   ptrString(pqPub),
			Preflight:        func(context.Context, string) error { return nil },
			Log:              &logBuf,
		})
		if err == nil {
			t.Fatal("Download succeeded on tampered binary")
		}
		if logBuf.Len() != 0 {
			t.Fatalf("Log on checksum mismatch = %q, want empty", logBuf.String())
		}
	})

	t.Run("no_manifest_log_when_pubkeys_empty_or_log_nil", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(payload)
		}))
		defer ts.Close()
		withAllowedURLPrefix(t, ts.URL+"/")

		var logBuf bytes.Buffer
		if err := Download(context.Background(), DownloadConfig{
			URL:            ts.URL + "/prod/tunn-bin",
			CacheDir:       t.TempDir(),
			WantSHA:        payloadSHA,
			ReleasePubKeys: ptrString(""),
			Preflight:      func(context.Context, string) error { return nil },
			Log:            &logBuf,
		}); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if logBuf.Len() != 0 {
			t.Fatalf("Log with empty pubkeys = %q, want empty", logBuf.String())
		}
	})
}

func TestParseExtArtifactFilename(t *testing.T) {
	t.Parallel()
	valid := []struct {
		file     string
		wantName string
		wantPlat string
	}{
		{"tunn-app-linux-amd64", "app", "linux/amd64"},
		{"tunn-app-darwin-arm64", "app", "darwin/arm64"},
		{"tunn-app-windows-amd64.exe", "app", "windows/amd64"},
		{"tunn-app-windows-arm64.exe", "app", "windows/arm64"},
		{"tunn-my-ext-linux-arm64", "my-ext", "linux/arm64"},
		{"tunn-foo-bar-2-windows-amd64.exe", "foo-bar-2", "windows/amd64"},
	}
	for _, tc := range valid {
		name, plat, ok := ParseExtArtifactFilename(tc.file)
		if !ok || name != tc.wantName || plat != tc.wantPlat {
			t.Errorf("ParseExtArtifactFilename(%q) = (%q, %q, %v), want (%q, %q, true)",
				tc.file, name, plat, ok, tc.wantName, tc.wantPlat)
		}
		fn, ok := ExtArtifactFilename(tc.wantName, tc.wantPlat)
		if !ok || fn != tc.file {
			t.Errorf("ExtArtifactFilename(%q, %q) = (%q, %v), want (%q, true)",
				tc.wantName, tc.wantPlat, fn, ok, tc.file)
		}
	}

	invalid := []string{
		"tunn-linux-amd64",
		"tunn-darwin-arm64",
		"tunn-windows-amd64.exe",
		"tunn-app-linux-amd64.exe",
		"tunn-app-windows-amd64",
		"tunn-app-freebsd-amd64",
		"tunn-APP-linux-amd64",
		"tunn--linux-amd64",
		"manifest.json",
		"SHA256SUMS",
	}
	for _, f := range invalid {
		if name, plat, ok := ParseExtArtifactFilename(f); ok {
			t.Errorf("ParseExtArtifactFilename(%q) = (%q, %q, true), want false", f, name, plat)
		}
	}
}

func TestUnifiedManifestExtensionsSignVerifyAndTamper(t *testing.T) {
	t.Parallel()
	signer, pubKey := genPQSigner(t)
	_, otherPubKey := genPQSigner(t)

	m := Manifest{
		V:         ManifestVersion,
		ReleaseTS: 1767350000,
		Clients: map[string]string{
			"linux/amd64":   strings.Repeat("a", 64),
			"darwin/arm64":  strings.Repeat("b", 64),
			"windows/amd64": strings.Repeat("c", 64),
		},
		Extensions: map[string]map[string]string{
			"app": {
				"linux/amd64":  strings.Repeat("1", 64),
				"darwin/arm64": strings.Repeat("2", 64),
			},
			"chat": {
				"linux/amd64": strings.Repeat("3", 64),
			},
		},
	}
	signed, err := SignManifest(m, signer)
	if err != nil {
		t.Fatalf("SignManifest: %v", err)
	}
	raw, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}

	got, err := ParseAndVerifyManifest(raw, pubKey)
	if err != nil {
		t.Fatalf("ParseAndVerifyManifest: %v", err)
	}
	if got.Extensions["app"]["linux/amd64"] != strings.Repeat("1", 64) {
		t.Fatalf("verified app linux/amd64 = %q", got.Extensions["app"]["linux/amd64"])
	}
	if got.Extensions["chat"]["linux/amd64"] != strings.Repeat("3", 64) {
		t.Fatalf("verified chat linux/amd64 = %q", got.Extensions["chat"]["linux/amd64"])
	}

	// Untrusted pubkey fails.
	if _, err := ParseAndVerifyManifest(raw, otherPubKey); err == nil {
		t.Fatal("expected signature verification failure with wrong pubkey")
	}

	// Tampering with any extension hash invalidates sig.
	tampered := signed
	tampered.Extensions = map[string]map[string]string{
		"app": {
			"linux/amd64":  strings.Repeat("9", 64),
			"darwin/arm64": strings.Repeat("2", 64),
		},
		"chat": {
			"linux/amd64": strings.Repeat("3", 64),
		},
	}
	tamperedRaw, _ := json.Marshal(tampered)
	if _, err := ParseAndVerifyManifest(tamperedRaw, pubKey); err == nil {
		t.Fatal("expected signature verification failure on tampered extension hash")
	}

	// Dropping an extension invalidates sig.
	dropped := signed
	dropped.Extensions = map[string]map[string]string{
		"app": signed.Extensions["app"],
	}
	droppedRaw, _ := json.Marshal(dropped)
	if _, err := ParseAndVerifyManifest(droppedRaw, pubKey); err == nil {
		t.Fatal("expected signature verification failure when extension is removed")
	}

	// Adding an unsigned extension invalidates sig.
	added := signed
	added.Extensions = map[string]map[string]string{
		"app":  signed.Extensions["app"],
		"chat": signed.Extensions["chat"],
		"evil": {"linux/amd64": strings.Repeat("e", 64)},
	}
	addedRaw, _ := json.Marshal(added)
	if _, err := ParseAndVerifyManifest(addedRaw, pubKey); err == nil {
		t.Fatal("expected signature verification failure when extension is added")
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

	signed, err := SignManifest(Manifest{
		V:         ManifestVersion,
		ReleaseTS: 1767350001,
		Clients: map[string]string{
			platform: strings.Repeat("a", 64),
		},
		Extensions: map[string]map[string]string{
			"app": {
				platform: wantSHA,
			},
		},
	}, signer)
	if err != nil {
		t.Fatalf("SignManifest: %v", err)
	}
	manifestBytes, _ := json.Marshal(signed)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/prod/" + ManifestFilename:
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
	if !strings.Contains(logBuf.String(), "verified manifest.json for app") {
		t.Errorf("log = %q, want verified manifest.json for app", logBuf.String())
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
