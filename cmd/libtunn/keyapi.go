// Ed25519 SSH identity generation C-API logic, kept out of the cgo file so it
// can be unit-tested and built under CGO_ENABLED=0: a Go test cannot import "C"
// itself, so the exported shim in export.go is one line and the JSON contract
// lives here (mirroring roomapi.go / socksapi.go / netifaceapi.go).
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
)

// parseSingleAuthorizedKey parses a single OpenSSH authorized_keys public-key
// line, rejecting empty input, key options, and trailing data or extra keys.
func parseSingleAuthorizedKey(line string) (ssh.PublicKey, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil, errors.New("empty authorized key")
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return nil, err
	}
	if len(options) != 0 {
		return nil, errors.New("authorized key must not include key options")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("authorized key must contain a single key")
	}
	return pub, nil
}

type ed25519GenerateRequest struct {
	Comment    string `json:"comment"`
	Passphrase string `json:"passphrase"`
}

type ed25519GenerateReply struct {
	PrivateKeyPEM     string `json:"private_key_pem"`
	PublicKeyOpenSSH  string `json:"public_key_openssh"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
}

// ed25519Generate generates a fresh Ed25519 SSH identity for the Flutter app's
// room identity enrollment and renders the JSON reply the C API returns:
//
//	{"private_key_pem":"<OpenSSH PEM>","public_key_openssh":"ssh-ed25519 <b64> [comment]","fingerprint_sha256":"SHA256:<b64>"}   on success
//	{"error":"..."}                                                                                                            on failure
//
// requestJSON is an optional JSON object {"comment":"...","passphrase":"..."}
// where either field may be omitted; "", "null", and "{}" all generate a key
// with no comment and no passphrase.
//
// The returned OpenSSH private key PEM, authorized_keys public key line, and
// SHA256 fingerprint are the exact strings the Flutter app stores and enrolls
// as its room identity. This reproduces and replaces the old Dart-side
// pinenacl generation (the app's GenerateSshKey path) so the Flutter client no
// longer depends on pinenacl.
func ed25519Generate(requestJSON string) string {
	var req ed25519GenerateRequest
	trimmed := strings.TrimSpace(requestJSON)
	if trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
			return errorJSON(fmt.Errorf("ed25519 generate request: %w", err))
		}
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return errorJSON(fmt.Errorf("ed25519 generate key: %w", err))
	}

	var block *pem.Block
	if req.Passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, req.Comment)
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, req.Comment, []byte(req.Passphrase))
	}
	if err != nil {
		return errorJSON(fmt.Errorf("ed25519 marshal private key: %w", err))
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return errorJSON(fmt.Errorf("ed25519 public key: %w", err))
	}

	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	if req.Comment != "" {
		pubLine += " " + req.Comment
	}

	return jsonString(ed25519GenerateReply{
		PrivateKeyPEM:     string(pem.EncodeToMemory(block)),
		PublicKeyOpenSSH:  pubLine,
		FingerprintSHA256: ssh.FingerprintSHA256(sshPub),
	})
}
