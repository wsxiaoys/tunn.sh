package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

func TestExposeHostKeyDerivation(t *testing.T) {
	t.Parallel()
	pem1, _ := mintHostKeyPEM(t)
	pem2, _ := mintHostKeyPEM(t)
	s1 := newSSHTestServer(t, Config{HostKeyPEM: pem1})
	s2 := newSSHTestServer(t, Config{HostKeyPEM: pem1})
	sOther := newSSHTestServer(t, Config{HostKeyPEM: pem2})

	if len(s1.exposeHostKey) != 32 {
		t.Fatalf("exposeHostKey invalid (len=%d)", len(s1.exposeHostKey))
	}
	lbl1 := mustExposeLabel(t, s1, "amber-otter-3k9m2a", "web")
	lbl2 := mustExposeLabel(t, s2, "amber-otter-3k9m2a", "web")
	lblOther := mustExposeLabel(t, sOther, "amber-otter-3k9m2a", "web")
	if lbl1 != lbl2 || lbl1 == lblOther {
		t.Fatalf("labels = (%q, %q, %q), want lbl1==lbl2!=lblOther", lbl1, lbl2, lblOther)
	}

	// Ephemeral host key derives valid 32-byte key.
	sEph, err := New(Config{Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	defer sEph.Close()
	if len(sEph.exposeHostKey) != 32 {
		t.Fatalf("ephemeral exposeHostKey len = %d, want 32", len(sEph.exposeHostKey))
	}
	mustExposeLabel(t, sEph, "amber-otter-3k9m2a", "web")

	// Non-Ed25519 (ECDSA) host key derives deterministic exposeHostKey via PKCS#8 IKM.
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecBlock, err := gossh.MarshalPrivateKey(ecPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := pem.EncodeToMemory(ecBlock)
	sEC1 := newSSHTestServer(t, Config{HostKeyPEM: ecPEM})
	sEC2 := newSSHTestServer(t, Config{HostKeyPEM: ecPEM})
	if mustExposeLabel(t, sEC1, "amber-otter-3k9m2a", "web") != mustExposeLabel(t, sEC2, "amber-otter-3k9m2a", "web") {
		t.Fatal("ECDSA edges derived different labels")
	}
}
