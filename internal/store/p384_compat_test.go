package store

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

func newECDSAP384Key(t *testing.T) (gossh.PublicKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if got := pk.Type(); got != gossh.KeyAlgoECDSA384 {
		t.Fatalf("key type = %q, want %q", got, gossh.KeyAlgoECDSA384)
	}
	return pk, KeyString(pk)
}

func TestECDSAP384KeyLifecycle(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	ownerPK, ownerKey := newECDSAP384Key(t)
	dev2PK, dev2Key := newECDSAP384Key(t)
	nodePK, nodeKey := newECDSAP384Key(t)
	rotNodePK, rotNodeKey := newECDSAP384Key(t)

	if got, err := NormalizeKey(ownerKey + " dev@Workstation-A.local\n"); err != nil || got != ownerKey {
		t.Fatalf("NormalizeKey(P-384) = (%q, %v), want (%q, nil)", got, err, ownerKey)
	}
	if got, want := KeyFingerprint(ownerKey), gossh.FingerprintSHA256(ownerPK); got != want || !strings.HasPrefix(got, "SHA256:") {
		t.Fatalf("KeyFingerprint(P-384) = %q, want %q", got, want)
	}

	room, err := s.CreateRoom(ownerKey + " dev@Workstation-A.local")
	if err != nil {
		t.Fatalf("CreateRoom(P-384): %v", err)
	}
	res, ok, err := s.Lookup(ownerKey)
	if err != nil || !ok || res.Room.ID != room.ID || !res.IsDevice() || res.Name() != "workstation-a" {
		t.Fatalf("Lookup(owner P-384) = (%+v, %v, %v)", res, ok, err)
	}
	if got, want := res.Device.Fingerprint(), gossh.FingerprintSHA256(ownerPK); got != want {
		t.Fatalf("Device.Fingerprint() = %q, want %q", got, want)
	}

	if _, err := s.EnrollDevice(room.ID, dev2Key, "desktop-p384"); err != nil {
		t.Fatalf("EnrollDevice(P-384): %v", err)
	}
	if got, ok, err := s.Lookup(dev2Key); err != nil || !ok || !got.IsDevice() || got.Device.Fingerprint() != gossh.FingerprintSHA256(dev2PK) {
		t.Fatalf("Lookup(enrolled device P-384) = (%+v, %v, %v)", got, ok, err)
	}

	// Enroll node with P-384 key and Ed25519 HostKey; rotating to another P-384
	// key must preserve HostKey and resolve cleanly.
	hostKey := newKey(t)
	if _, err := s.EnrollNode(room.ID, nodeKey, EnrollNodeOptions{Name: "box-p384", HostKey: hostKey}); err != nil {
		t.Fatalf("EnrollNode(P-384): %v", err)
	}
	if got, ok, err := s.Lookup(nodeKey); err != nil || !ok || !got.IsNode() || got.Node.Fingerprint() != gossh.FingerprintSHA256(nodePK) {
		t.Fatalf("Lookup(node P-384) = (%+v, %v, %v)", got, ok, err)
	}

	rot, err := s.RotateNodeKey(room.ID, nodeKey, rotNodeKey)
	if err != nil {
		t.Fatalf("RotateNodeKey(P-384): %v", err)
	}
	if rot.Key != rotNodeKey || rot.HostKey != hostKey {
		t.Fatalf("rotated node = %+v, want Key=%q HostKey=%q", rot, rotNodeKey, hostKey)
	}

	// Reload from disk and confirm all P-384 keys survive persistence.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(reload): %v", err)
	}
	for label, tc := range map[string]struct {
		key      string
		wantDev  bool
		wantNode bool
		wantFP   string
	}{
		"owner":   {ownerKey, true, false, gossh.FingerprintSHA256(ownerPK)},
		"device2": {dev2Key, true, false, gossh.FingerprintSHA256(dev2PK)},
		"node":    {rotNodeKey, false, true, gossh.FingerprintSHA256(rotNodePK)},
	} {
		got, ok, err := s2.Lookup(tc.key)
		if err != nil || !ok || got.Room.ID != room.ID || got.IsDevice() != tc.wantDev || got.IsNode() != tc.wantNode {
			t.Fatalf("reload Lookup(%s) = (%+v, %v, %v)", label, got, ok, err)
		}
		if tc.wantDev && got.Device.Fingerprint() != tc.wantFP {
			t.Fatalf("reload %s fp = %q, want %q", label, got.Device.Fingerprint(), tc.wantFP)
		}
		if tc.wantNode && got.Node.Fingerprint() != tc.wantFP {
			t.Fatalf("reload %s fp = %q, want %q", label, got.Node.Fingerprint(), tc.wantFP)
		}
	}
}
