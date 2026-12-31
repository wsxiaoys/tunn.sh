package relayproto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type vectorsFile struct {
	SignIn struct {
		Seed        string `json:"seed"`
		Key         string `json:"key"`
		Fingerprint string `json:"fingerprint"`
		Nonce       string `json:"nonce"`
		Origin      string `json:"origin"`
		Host        string `json:"host"`
		Message     string `json:"message"`
		Sig         string `json:"sig"`
	} `json:"signin"`
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

func sshEd25519Blob(pub ed25519.PublicKey) []byte {
	const algo = "ssh-ed25519"
	buf := make([]byte, 0, 4+len(algo)+4+len(pub))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(algo)))
	buf = append(buf, algo...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(pub)))
	return append(buf, pub...)
}

func TestSignInVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "relayproto", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vf vectorsFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatal(err)
	}
	v := vf.SignIn

	seed := mustHex(t, v.Seed)
	nonce := mustHex(t, v.Nonce)
	wantMsg := mustHex(t, v.Message)
	wantSig := mustHex(t, v.Sig)

	gotMsg := SignInMessage(nonce, v.Origin, v.Host)
	if !bytes.Equal(gotMsg, wantMsg) {
		t.Fatalf("SignInMessage = %x, want %x", gotMsg, wantMsg)
	}

	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)

	blob := sshEd25519Blob(pub)
	if gotKey := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob); gotKey != v.Key {
		t.Fatalf("key = %q, want %q", gotKey, v.Key)
	}
	sum := sha256.Sum256(blob)
	if gotFP := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]); gotFP != v.Fingerprint {
		t.Fatalf("fingerprint = %q, want %q", gotFP, v.Fingerprint)
	}

	gotSig := ed25519.Sign(priv, gotMsg)
	if !bytes.Equal(gotSig, wantSig) {
		t.Fatalf("sig = %x, want %x", gotSig, wantSig)
	}
	if !ed25519.Verify(pub, gotMsg, wantSig) {
		t.Fatal("ed25519.Verify failed on vector signature")
	}
	if ed25519.Verify(pub, SignInMessage(nonce, v.Origin, "evil.tunn.sh"), wantSig) {
		t.Fatal("ed25519.Verify accepted wrong host")
	}
	if ed25519.Verify(pub, SignInMessage(nonce, "https://evil.tunn.sh", v.Host), wantSig) {
		t.Fatal("ed25519.Verify accepted wrong origin")
	}
}

func TestSSHAuthMessage(t *testing.T) {
	t.Parallel()
	if SSHAuthHeader != "X-Tunn-Auth" {
		t.Fatalf("SSHAuthHeader = %q, want X-Tunn-Auth", SSHAuthHeader)
	}
	if SSHAuthDomain != "tunn.sh-ssh-443" {
		t.Fatalf("SSHAuthDomain = %q, want tunn.sh-ssh-443", SSHAuthDomain)
	}
	if got, want := SSHAuthMessage("GET", "/", "tunn.sh", "1700000000"), "tunn.sh-ssh-443\nGET\n/\ntunn.sh\n1700000000"; got != want {
		t.Fatalf("SSHAuthMessage(GET /) = %q, want %q", got, want)
	}
	if got, want := SSHAuthMessage("POST", "/v1/ssh", "tunn.sh:8443", "1700000001"), "tunn.sh-ssh-443\nPOST\n/v1/ssh\ntunn.sh:8443\n1700000001"; got != want {
		t.Fatalf("SSHAuthMessage(POST /v1/ssh) = %q, want %q", got, want)
	}
}
