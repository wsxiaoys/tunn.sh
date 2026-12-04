package pushbox

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

func TestSealedBoxOpensForDeviceAndNotEdge(t *testing.T) {
	devicePub, devicePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, edgePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	sshPub, err := ssh.NewPublicKey(devicePub)
	if err != nil {
		t.Fatal(err)
	}
	authLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	xPub, err := X25519PublicFromSSH(authLine)
	if err != nil {
		t.Fatalf("X25519PublicFromSSH: %v", err)
	}

	want := proto.NotifyPayload{
		Room:  "calm-otter-42",
		Node:  "workstation-a",
		Tab:   "w1:t2",
		Kind:  proto.NotifyKindPermission,
		Title: "workstation-a · agents",
		Body:  "Allow git push?",
		TS:    1700000123,
	}

	sealed, err := SealPayload(xPub, want)
	if err != nil {
		t.Fatalf("SealPayload: %v", err)
	}

	// Ciphertext must not leak plaintext strings (blind relay).
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatalf("sealed payload is not valid base64: %v", err)
	}
	for _, secret := range []string{want.Room, want.Node, want.Tab, want.Body, want.Title} {
		if strings.Contains(sealed, secret) || strings.Contains(string(raw), secret) {
			t.Fatalf("ciphertext leaked plaintext substring %q", secret)
		}
	}

	// Device opens the sealed box with its private key.
	got, err := OpenPayload(devicePriv, sealed)
	if err != nil {
		t.Fatalf("OpenPayload(devicePriv): %v", err)
	}
	if got != want {
		t.Fatalf("opened payload = %+v, want %+v", got, want)
	}

	// Edge (or any other key holder) cannot open the box.
	if _, err := OpenPayload(edgePriv, sealed); err == nil {
		t.Fatal("edge private key opened a sealed box meant for the device")
	}

	// Tampered ciphertext is rejected.
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := OpenPayload(devicePriv, base64.StdEncoding.EncodeToString(tampered)); err == nil {
		t.Fatal("tampered sealed box was accepted")
	}
}
