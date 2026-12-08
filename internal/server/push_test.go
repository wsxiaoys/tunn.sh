package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

func newTestSigner(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func dialSSH(t *testing.T, addr string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func runSSH(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	err = sess.Run(cmd)
	code := 0
	if err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%q: %v", cmd, err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

func TestPushRegisterAndUnregister(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s, err := New(Config{
		RedisURL:    "redis://" + mr.Addr(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })
	addr := ln.Addr().String()

	adminSigner := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}

	appSigner := newTestSigner(t)
	mem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(appSigner.PublicKey())), "app-ios")
	if err != nil {
		t.Fatal(err)
	}
	wantFP := mem.Fingerprint()
	if wantFP != gossh.FingerprintSHA256(appSigner.PublicKey()) {
		t.Fatalf("member fingerprint %q != signer fingerprint %q", wantFP, gossh.FingerprintSHA256(appSigner.PublicKey()))
	}

	appClient := dialSSH(t, addr, appSigner)
	adminClient := dialSSH(t, addr, adminSigner)

	// Valid registration with 64-char mixed-case hex token.
	upperToken := "0123456789ABCDEF0123456789abcdef0123456789ABCDEF0123456789abcdef"
	lowerToken := strings.ToLower(upperToken)
	out, stderr, code := runSSH(t, appClient, "push register --platform ios --env prod --token "+upperToken)
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("push register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}

	rawKey := "tunn:push:" + wantFP
	raw, err := mr.Get(rawKey)
	if err != nil {
		t.Fatalf("mr.Get(%q): %v", rawKey, err)
	}
	var ep store.PushEndpoint
	if err := json.Unmarshal([]byte(raw), &ep); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	if ep.FP != wantFP || ep.RoomID != room.ID || ep.Platform != "ios" || ep.Env != "prod" || ep.Token != lowerToken || ep.UpdatedAt.IsZero() {
		t.Fatalf("stored PushEndpoint = %+v; want fp=%q room=%q ios/prod token=%q", ep, wantFP, room.ID, lowerToken)
	}
	if ttl := mr.TTL(rawKey); ttl != 0 {
		t.Fatalf("TTL(%q) = %v; want 0", rawKey, ttl)
	}

	// Non-app key (KindSSH room admin) is refused with exit 1.
	_, stderr, code = runSSH(t, adminClient, "push register --platform ios --env prod --token "+lowerToken)
	if code != 1 || stderr == "" {
		t.Fatalf("admin push register = code %d, stderr %q; want exit 1", code, stderr)
	}

	// Validation errors exit 2 with a single-line usage on stderr.
	for _, cmd := range []string{
		"push",
		"push nope",
		"push register --platform windows --env prod --token deadbeef",
		"push register --platform ios --env staging --token deadbeef",
		"push register --platform ios --env prod --token not-hex!",
		"push register --platform ios --env prod --token " + strings.Repeat("a", 65),
		"push register --platform ios --env prod --token ''",
		"push register --unknown foo",
		"push unregister extra",
	} {
		_, stderr, code := runSSH(t, appClient, cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", cmd, stderr)
		}
	}

	// Unregister removes the record and is idempotent (exits 0 twice).
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("first push unregister = code %d, stderr %q; want 0", code, stderr)
	}
	if mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after push unregister", rawKey)
	}
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("second push unregister = code %d, stderr %q; want 0", code, stderr)
	}
}

func TestPushRegisterAndUnregisterAndroid(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s, err := New(Config{
		RedisURL:    "redis://" + mr.Addr(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })
	addr := ln.Addr().String()

	adminSigner := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}

	appSigner := newTestSigner(t)
	mem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(appSigner.PublicKey())), "app-android")
	if err != nil {
		t.Fatal(err)
	}
	wantFP := mem.Fingerprint()
	appClient := dialSSH(t, addr, appSigner)

	// Realistic FCM registration token with mixed case, colon, hyphen, and underscore.
	fcmToken := "fCm_Token-123:APA91bH-9_0aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789"
	out, stderr, code := runSSH(t, appClient, "push register --platform android --env prod --token "+fcmToken)
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("android push register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}

	rawKey := "tunn:push:" + wantFP
	raw, err := mr.Get(rawKey)
	if err != nil {
		t.Fatalf("mr.Get(%q): %v", rawKey, err)
	}
	var ep store.PushEndpoint
	if err := json.Unmarshal([]byte(raw), &ep); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	if ep.FP != wantFP || ep.RoomID != room.ID || ep.Platform != "android" || ep.Env != "prod" || ep.Token != fcmToken || ep.UpdatedAt.IsZero() {
		t.Fatalf("stored PushEndpoint = %+v; want fp=%q room=%q android/prod token=%q", ep, wantFP, room.ID, fcmToken)
	}
	if ttl := mr.TTL(rawKey); ttl != 0 {
		t.Fatalf("TTL(%q) = %v; want 0", rawKey, ttl)
	}

	// Maximum length (512 chars) with sandbox env succeeds and preserves exact case.
	maxToken := "Aa1:_-_" + strings.Repeat("Zz", 252) + "9"
	if len(maxToken) != 512 {
		t.Fatalf("maxToken len = %d, want 512", len(maxToken))
	}
	if out, stderr, code := runSSH(t, appClient, "push register --platform android --env sandbox --token "+maxToken); code != 0 || out != "" || stderr != "" {
		t.Fatalf("android 512-char register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}
	raw, err = mr.Get(rawKey)
	if err != nil {
		t.Fatalf("mr.Get(%q): %v", rawKey, err)
	}
	if err := json.Unmarshal([]byte(raw), &ep); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	if ep.Platform != "android" || ep.Env != "sandbox" || ep.Token != maxToken {
		t.Fatalf("stored 512-char PushEndpoint = %+v; want android/sandbox token len 512", ep)
	}

	// Invalid Android tokens exit 2 with single-line usage on stderr.
	for _, cmd := range []string{
		"push register --platform android --env prod --token ''",
		"push register --platform android --env prod --token '   '",
		"push register --platform android --env prod --token 'abc def'",
		"push register --platform android --env prod --token 'abc!def'",
		"push register --platform android --env prod --token 'abc/def'",
		"push register --platform android --env prod --token 'abc+def='",
		"push register --platform android --env prod --token " + strings.Repeat("A", 513),
		"push register --platform android --env staging --token " + fcmToken,
	} {
		_, stderr, code := runSSH(t, appClient, cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", cmd, stderr)
		}
	}

	// Unregister removes the Android record and is idempotent.
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("first android push unregister = code %d, stderr %q; want 0", code, stderr)
	}
	if mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after android push unregister", rawKey)
	}
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("second android push unregister = code %d, stderr %q; want 0", code, stderr)
	}
}

func TestNormalizePushToken(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		platform string
		raw      string
		want     string
		wantOK   bool
	}{
		{"ios hex lowercased", "ios", "  DeAdBeEf09  ", "deadbeef09", true},
		{"ios max 64", "ios", strings.Repeat("AB", 32), strings.Repeat("ab", 32), true},
		{"ios 65 rejected", "ios", strings.Repeat("a", 65), "", false},
		{"ios non-hex rejected", "ios", "dead:beef", "", false},
		{"android preserves case and symbols", "android", " \tAbC:123_xYz-9\n ", "AbC:123_xYz-9", true},
		{"android max 512", "android", strings.Repeat("Ab", 256), strings.Repeat("Ab", 256), true},
		{"android 513 rejected", "android", strings.Repeat("A", 513), "", false},
		{"android empty rejected", "android", "   ", "", false},
		{"android embedded space rejected", "android", "abc def", "", false},
		{"android embedded tab rejected", "android", "abc\tdef", "", false},
		{"android embedded newline rejected", "android", "abc\ndef", "", false},
		{"android control char rejected", "android", "abc\x00def", "", false},
		{"android bad punctuation rejected", "android", "abc.def", "", false},
		{"android non-ascii rejected", "android", "abcédef", "", false},
		{"unknown platform rejected", "web", "deadbeef", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := normalizePushToken(tc.platform, tc.raw)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("normalizePushToken(%q, %q) = (%q, %v), want (%q, %v)", tc.platform, tc.raw, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestPushLocalStoreUnavailable(t *testing.T) {
	t.Parallel()
	d := newDeviceServer(t)
	c := d.client(t)

	_, stderr, code := d.run(t, c, "push register --platform ios --env sandbox --token deadbeef")
	if code != 1 || stderr == "" {
		t.Fatalf("local push register = code %d, stderr %q; want exit 1", code, stderr)
	}
	_, stderr, code = d.run(t, c, "push unregister")
	if code != 1 || stderr == "" {
		t.Fatalf("local push unregister = code %d, stderr %q; want exit 1", code, stderr)
	}
	_, stderr, code = d.run(t, c, "push live --enabled true --platform ios --env sandbox")
	if code != 1 || stderr == "" {
		t.Fatalf("local push live = code %d, stderr %q; want exit 1", code, stderr)
	}
}

func TestPushLiveIOSAndroidAndRegisterPreservation(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s, err := New(Config{
		RedisURL:    "redis://" + mr.Addr(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })
	addr := ln.Addr().String()

	adminSigner := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	iosSigner := newTestSigner(t)
	iosMem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(iosSigner.PublicKey())), "app-ios")
	if err != nil {
		t.Fatal(err)
	}
	androidSigner := newTestSigner(t)
	androidMem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(androidSigner.PublicKey())), "app-android")
	if err != nil {
		t.Fatal(err)
	}

	adminClient := dialSSH(t, addr, adminSigner)
	iosClient := dialSSH(t, addr, iosSigner)
	androidClient := dialSSH(t, addr, androidSigner)

	readEP := func(fp string) store.PushEndpoint {
		t.Helper()
		raw, err := mr.Get("tunn:push:" + fp)
		if err != nil {
			t.Fatalf("mr.Get(tunn:push:%s): %v", fp, err)
		}
		var ep store.PushEndpoint
		if err := json.Unmarshal([]byte(raw), &ep); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return ep
	}

	// Non-app key is refused with exit 1.
	if _, stderr, code := runSSH(t, adminClient, "push live --enabled true --platform ios --env prod"); code != 1 || stderr == "" {
		t.Fatalf("admin push live = code %d, stderr %q; want exit 1", code, stderr)
	}

	// Disabling when no endpoint exists is idempotent (exit 0, creates nothing).
	if out, stderr, code := runSSH(t, iosClient, "push live --enabled false"); code != 0 || out != "" || stderr != "" {
		t.Fatalf("push live --enabled false (missing) = code %d, out %q, err %q; want 0", code, out, stderr)
	}
	if mr.Exists("tunn:push:" + iosMem.Fingerprint()) {
		t.Fatal("push live --enabled false created an endpoint when none existed")
	}

	// Enabling without an existing endpoint requires --platform and --env.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true"); code != 2 || !strings.Contains(stderr, "usage:") {
		t.Fatalf("push live missing platform/env = code %d, stderr %q; want exit 2", code, stderr)
	}

	// Enable iOS live with platform/env and mixed-case start-token (no prior register).
	if out, stderr, code := runSSH(t, iosClient, "push live --enabled=true --platform ios --env sandbox --start-token DeAdBeEf01"); code != 0 || out != "" || stderr != "" {
		t.Fatalf("ios push live enable = code %d, out %q, err %q; want 0", code, out, stderr)
	}
	ep := readEP(iosMem.Fingerprint())
	if !ep.LiveEnabled || ep.Platform != "ios" || ep.Env != "sandbox" || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "" {
		t.Fatalf("stored iOS live EP = %+v", ep)
	}
	if !s.Mesh.HasLiveSubscriber(room.ID) {
		t.Fatal("HasLiveSubscriber = false after enable, want true")
	}

	claimer := s.Mesh.Store.(store.LiveStartClaimer)
	claimKey := "tunn:push:live-start:" + iosMem.Fingerprint()
	seedClaim := func() {
		t.Helper()
		if ok, err := claimer.ClaimLiveStart(iosMem.Fingerprint(), "deadbeef01", time.Minute); err != nil || !ok {
			t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
		}
	}

	// Re-sending the same start-token without update/clear keeps an active claim.
	seedClaim()
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --start-token deadbeef01"); code != 0 || stderr != "" {
		t.Fatalf("ios same start-token = code %d, stderr %q; want 0", code, stderr)
	}
	if !mr.Exists(claimKey) {
		t.Fatal("same start-token unexpectedly released live-start claim")
	}

	// Upload update-token without repeating platform/env or start-token -> preserves start-token and keeps live-start claim
	// so a concurrent edge that read empty LiveUpdateToken cannot win ClaimLiveStart and send a duplicate push-to-start.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --update-token CAFEBABE02"); code != 0 || stderr != "" {
		t.Fatalf("ios push live update-token = code %d, stderr %q; want 0", code, stderr)
	}
	if !mr.Exists(claimKey) {
		t.Fatal("update-token upload unexpectedly released live-start claim")
	}
	ep = readEP(iosMem.Fingerprint())
	if !ep.LiveEnabled || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "cafebabe02" || ep.Platform != "ios" || ep.Env != "sandbox" {
		t.Fatalf("after update-token EP = %+v", ep)
	}

	// Routine `push register` for the same (roomID, platform) preserves LiveEnabled & live tokens!
	if _, stderr, code := runSSH(t, iosClient, "push register --platform ios --env prod --token 0123456789abcdef"); code != 0 || stderr != "" {
		t.Fatalf("ios push register refresh = code %d, stderr %q; want 0", code, stderr)
	}
	ep = readEP(iosMem.Fingerprint())
	if ep.Token != "0123456789abcdef" || ep.Env != "prod" || !ep.LiveEnabled || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "cafebabe02" {
		t.Fatalf("push register wiped live fields: %+v", ep)
	}

	// Clear update-token while preserving start-token and LiveEnabled, and releases live-start claim.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --clear-update-token"); code != 0 || stderr != "" {
		t.Fatalf("ios clear-update-token = code %d, stderr %q; want 0", code, stderr)
	}
	if mr.Exists(claimKey) {
		t.Fatal("clear-update-token did not release live-start claim")
	}
	ep = readEP(iosMem.Fingerprint())
	if !ep.LiveEnabled || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "" {
		t.Fatalf("after clear-update-token EP = %+v", ep)
	}

	// Rotating start-token releases any prior live-start claim.
	seedClaim()
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --start-token feedface09"); code != 0 || stderr != "" {
		t.Fatalf("ios rotated start-token = code %d, stderr %q; want 0", code, stderr)
	}
	if mr.Exists(claimKey) {
		t.Fatal("rotated start-token did not release live-start claim")
	}

	// Disable iOS live clears LiveEnabled, LiveStartToken, LiveUpdateToken, and live-start claim, while keeping device Token.
	seedClaim()
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled false"); code != 0 || stderr != "" {
		t.Fatalf("ios disable live = code %d, stderr %q; want 0", code, stderr)
	}
	if mr.Exists(claimKey) {
		t.Fatal("push live --enabled false did not release live-start claim")
	}
	ep = readEP(iosMem.Fingerprint())
	if ep.LiveEnabled || ep.LiveStartToken != "" || ep.LiveUpdateToken != "" || ep.Token != "0123456789abcdef" {
		t.Fatalf("after disable EP = %+v", ep)
	}
	if s.Mesh.HasLiveSubscriber(room.ID) {
		t.Fatal("HasLiveSubscriber = true after disable, want false")
	}

	// Android register + enable live (reusing existing platform/env).
	if _, stderr, code := runSSH(t, androidClient, "push register --platform android --env prod --token fcm_tok:123"); code != 0 || stderr != "" {
		t.Fatalf("android register = code %d, stderr %q; want 0", code, stderr)
	}
	if _, stderr, code := runSSH(t, androidClient, "push live --enabled true"); code != 0 || stderr != "" {
		t.Fatalf("android enable live = code %d, stderr %q; want 0", code, stderr)
	}
	aep := readEP(androidMem.Fingerprint())
	if !aep.LiveEnabled || aep.Platform != "android" || aep.Token != "fcm_tok:123" {
		t.Fatalf("android live EP = %+v", aep)
	}

	// Validation errors exit 2 with single-line usage.
	for _, tc := range []struct {
		client *gossh.Client
		cmd    string
	}{
		{iosClient, "push live"},
		{iosClient, "push live --enabled maybe"},
		{iosClient, "push live --enabled true --start-token not-hex!"},
		{iosClient, "push live --enabled true --start-token " + strings.Repeat("a", 513)},
		{iosClient, "push live --enabled true --update-token zz"},
		{iosClient, "push live --enabled true --update-token abcd --clear-update-token"},
		{iosClient, "push live --enabled false --start-token abcd"},
		{iosClient, "push live --enabled true extra"},
		{androidClient, "push live --enabled true --start-token deadbeef"},
		{androidClient, "push live --enabled true --update-token deadbeef"},
		{androidClient, "push live --enabled true --clear-update-token"},
	} {
		_, stderr, code := runSSH(t, tc.client, tc.cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", tc.cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", tc.cmd, stderr)
		}
	}
}

type fakeLivePushProvider struct {
	liveCh chan struct {
		ep      push.Endpoint
		summary push.LiveSummary
	}
}

func (f *fakeLivePushProvider) Push(context.Context, push.Endpoint, *proto.AlertEnvelope) error {
	return nil
}

func (f *fakeLivePushProvider) Dismiss(context.Context, push.Endpoint, *proto.AlertDismiss) error {
	return nil
}

func (f *fakeLivePushProvider) PushLive(_ context.Context, ep push.Endpoint, summary push.LiveSummary) error {
	f.liveCh <- struct {
		ep      push.Endpoint
		summary push.LiveSummary
	}{ep: ep, summary: summary}
	return nil
}

func TestPushRegisterTriggersLiveWhenAlreadyEnabled(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s, err := New(Config{
		RedisURL:    "redis://" + mr.Addr(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	prov := &fakeLivePushProvider{
		liveCh: make(chan struct {
			ep      push.Endpoint
			summary push.LiveSummary
		}, 8),
	}
	reg := s.Mesh.Store.(store.PushRegistry)
	sender := push.NewSender(prov, reg, push.SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	s.Mesh.Push = sender
	s.LivePush = push.NewLiveCoordinator(s.Mesh.Store, sender, s.Mesh.RoomAgentCounts, push.LiveOptions{
		Debounce: 20 * time.Millisecond,
	})
	s.Mesh.SetLiveObserver(s.LivePush)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })
	addr := ln.Addr().String()

	adminSigner := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner := newTestSigner(t)
	nodeKey := store.KeyString(nodeSigner.PublicKey())
	if _, err := s.Mesh.AddMember(room.ID, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	androidSigner := newTestSigner(t)
	androidMem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(androidSigner.PublicKey())), "pixel")
	if err != nil {
		t.Fatal(err)
	}

	// Connect a node tunnel and publish active counts.
	c1, c2 := net.Pipe()
	go func() { _ = s.Mesh.Serve(c2, nodeKey, "") }()
	ys, err := yamux.Client(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ys.Close() })
	st, err := ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(proto.Msg{Type: proto.TypeHello, Version: proto.Version, HostKey: "ssh-ed25519 AAAA", Platform: "linux/amd64", Streams: []string{proto.StreamSSH}}); err != nil {
		t.Fatal(err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v)", w, err)
	}
	if err := ctrl.Send(proto.Msg{
		Type:   proto.TypeAgents,
		Seq:    1,
		Blob:   &proto.AgentsBlob{CT: "ct", Sig: "sig", Keys: map[string]string{androidMem.Fingerprint(): "dek"}},
		Counts: &proto.AgentCounts{Working: 2},
	}); err != nil {
		t.Fatal(err)
	}

	androidClient := dialSSH(t, addr, androidSigner)

	// Step 1: Android enables live BEFORE registering its FCM token -> no push yet.
	if _, stderr, code := runSSH(t, androidClient, "push live --enabled true --platform android --env prod"); code != 0 || stderr != "" {
		t.Fatalf("android push live before register = code %d, stderr %q", code, stderr)
	}
	select {
	case got := <-prov.liveCh:
		t.Fatalf("unexpected live push before FCM token registered: %+v", got)
	case <-time.After(80 * time.Millisecond):
	}

	// Step 2: Android registers its FCM token -> preserves LiveEnabled=true AND
	// schedules an immediate live summary sync.
	const fcmTok = "fcm_tok:late_register_123"
	if _, stderr, code := runSSH(t, androidClient, "push register --platform android --env prod --token "+fcmTok); code != 0 || stderr != "" {
		t.Fatalf("android push register = code %d, stderr %q", code, stderr)
	}
	select {
	case got := <-prov.liveCh:
		if got.ep.FP != androidMem.Fingerprint() || got.ep.Token != fcmTok ||
			got.summary.Event != push.LiveEventUpdate || got.summary.Working != 2 {
			t.Fatalf("unexpected live push after late register: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live push triggered by push register when LiveEnabled is already true")
	}
}

func TestPushLiveClearUpdateTokenAllowsRestart(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s, err := New(Config{
		RedisURL:    "redis://" + mr.Addr(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	prov := &fakeLivePushProvider{
		liveCh: make(chan struct {
			ep      push.Endpoint
			summary push.LiveSummary
		}, 8),
	}
	reg := s.Mesh.Store.(store.PushRegistry)
	sender := push.NewSender(prov, reg, push.SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	s.Mesh.Push = sender
	s.LivePush = push.NewLiveCoordinator(s.Mesh.Store, sender, s.Mesh.RoomAgentCounts, push.LiveOptions{
		Debounce: 20 * time.Millisecond,
	})
	s.Mesh.SetLiveObserver(s.LivePush)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })
	addr := ln.Addr().String()

	adminSigner := newTestSigner(t)
	room, err := s.Mesh.Store.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner := newTestSigner(t)
	nodeKey := store.KeyString(nodeSigner.PublicKey())
	if _, err := s.Mesh.AddMember(room.ID, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	iosSigner := newTestSigner(t)
	iosMem, err := s.Mesh.AddDevice(room.ID, string(gossh.MarshalAuthorizedKey(iosSigner.PublicKey())), "iphone")
	if err != nil {
		t.Fatal(err)
	}
	iosFP := iosMem.Fingerprint()

	c1, c2 := net.Pipe()
	go func() { _ = s.Mesh.Serve(c2, nodeKey, "") }()
	ys, err := yamux.Client(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ys.Close() })
	st, err := ys.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(proto.Msg{Type: proto.TypeHello, Version: proto.Version, HostKey: "ssh-ed25519 AAAA", Platform: "linux/amd64", Streams: []string{proto.StreamSSH}}); err != nil {
		t.Fatal(err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v)", w, err)
	}

	var seq uint64
	sendCounts := func(counts *proto.AgentCounts) {
		t.Helper()
		seq++
		if err := ctrl.Send(proto.Msg{
			Type:   proto.TypeAgents,
			Seq:    seq,
			Blob:   &proto.AgentsBlob{CT: "ct", Sig: "sig", Keys: map[string]string{iosFP: "dek"}},
			Counts: counts,
		}); err != nil {
			t.Fatal(err)
		}
	}

	iosClient := dialSSH(t, addr, iosSigner)

	// 1. Enable iOS live with start-token (no update-token) while an agent is working.
	sendCounts(&proto.AgentCounts{Working: 1})
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --platform ios --env prod --start-token deadbeef01"); code != 0 || stderr != "" {
		t.Fatalf("ios push live enable = code %d, stderr %q", code, stderr)
	}
	select {
	case got := <-prov.liveCh:
		if got.ep.FP != iosFP || got.ep.Token != "deadbeef01" ||
			got.ep.TokenKind != push.TokenKindLiveStart ||
			got.summary.Event != push.LiveEventStart || got.summary.Working != 1 {
			t.Fatalf("unexpected initial live start: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial LiveEventStart")
	}

	claimKey := "tunn:push:live-start:" + iosFP
	if !mr.Exists(claimKey) {
		t.Fatalf("expected live-start claim key %q to exist after LiveEventStart", claimKey)
	}

	// 2. Idle -> active cycle without uploading LiveUpdateToken must NOT send a duplicate LiveEventStart.
	sendCounts(&proto.AgentCounts{Done: 1})
	time.Sleep(60 * time.Millisecond)
	sendCounts(&proto.AgentCounts{Working: 1})
	select {
	case extra := <-prov.liveCh:
		t.Fatalf("unexpected duplicate live push across idle->active cycle: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// 3. Drop to idle, then run `push live --enabled=true --clear-update-token`.
	// This must release the Redis start claim and clear local subscriber state.
	sendCounts(&proto.AgentCounts{Done: 1})
	time.Sleep(60 * time.Millisecond)
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --clear-update-token"); code != 0 || stderr != "" {
		t.Fatalf("ios clear-update-token = code %d, stderr %q", code, stderr)
	}
	if mr.Exists(claimKey) {
		t.Fatalf("expected live-start claim key %q to be released by --clear-update-token", claimKey)
	}
	// Wait past the debounce from --clear-update-token while still idle (no push).
	select {
	case extra := <-prov.liveCh:
		t.Fatalf("unexpected live push while idle after --clear-update-token: %+v", extra)
	case <-time.After(80 * time.Millisecond):
	}

	// 4. Next active cycle must now send a fresh LiveEventStart.
	sendCounts(&proto.AgentCounts{Working: 1})
	select {
	case got := <-prov.liveCh:
		if got.ep.FP != iosFP || got.ep.Token != "deadbeef01" ||
			got.ep.TokenKind != push.TokenKindLiveStart ||
			got.summary.Event != push.LiveEventStart || got.summary.Working != 1 {
			t.Fatalf("unexpected live start after --clear-update-token: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LiveEventStart after --clear-update-token")
	}
}
