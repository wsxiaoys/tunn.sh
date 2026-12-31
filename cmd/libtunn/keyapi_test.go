package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// parseOpenSSHUnencryptedComment extracts the embedded comment field from an
// unencrypted openssh-key-v1 PEM block so tests can verify the private key
// round-trips the requested comment.
func parseOpenSSHUnencryptedComment(t *testing.T, pemBytes []byte) string {
	t.Helper()
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatalf("failed to decode PEM block")
	}
	const magic = "openssh-key-v1\x00"
	if !bytes.HasPrefix(block.Bytes, []byte(magic)) {
		t.Fatalf("PEM block does not start with %q", magic)
	}
	rest := block.Bytes[len(magic):]
	readString := func(b []byte) ([]byte, []byte) {
		if len(b) < 4 {
			t.Fatalf("truncated openssh-key-v1 string length")
		}
		n := binary.BigEndian.Uint32(b[:4])
		b = b[4:]
		if uint64(len(b)) < uint64(n) {
			t.Fatalf("truncated openssh-key-v1 string payload (need %d, have %d)", n, len(b))
		}
		return b[:n], b[n:]
	}
	cipherName, rest := readString(rest)
	if string(cipherName) != "none" {
		t.Fatalf("expected unencrypted key (cipher=none), got %q", cipherName)
	}
	_, rest = readString(rest) // kdfname
	_, rest = readString(rest) // kdfoptions
	if len(rest) < 4 {
		t.Fatalf("truncated openssh-key-v1 key count")
	}
	if nkeys := binary.BigEndian.Uint32(rest[:4]); nkeys != 1 {
		t.Fatalf("expected 1 key, got %d", nkeys)
	}
	rest = rest[4:]
	_, rest = readString(rest) // public key
	privBlob, _ := readString(rest)
	if len(privBlob) < 8 {
		t.Fatalf("truncated openssh-key-v1 private blob")
	}
	privBlob = privBlob[8:]            // check1, check2
	_, privBlob = readString(privBlob) // keytype ("ssh-ed25519")
	_, privBlob = readString(privBlob) // pub (32 bytes)
	_, privBlob = readString(privBlob) // priv (64 bytes)
	comment, _ := readString(privBlob)
	return string(comment)
}

func assertValidReplyShape(t *testing.T, reply map[string]any) (pemStr, pubLine, fp string) {
	t.Helper()
	if reply["error"] != nil {
		t.Fatalf("unexpected error reply: %v", reply)
	}
	if len(reply) != 3 {
		t.Fatalf("reply has %d fields, want exactly 3 (private_key_pem, public_key_openssh, fingerprint_sha256): %v", len(reply), reply)
	}
	var ok bool
	if pemStr, ok = reply["private_key_pem"].(string); !ok || pemStr == "" {
		t.Fatalf("private_key_pem missing or empty in %v", reply)
	}
	if pubLine, ok = reply["public_key_openssh"].(string); !ok || pubLine == "" {
		t.Fatalf("public_key_openssh missing or empty in %v", reply)
	}
	if fp, ok = reply["fingerprint_sha256"].(string); !ok || fp == "" {
		t.Fatalf("fingerprint_sha256 missing or empty in %v", reply)
	}
	return pemStr, pubLine, fp
}

func TestEd25519GenerateParity(t *testing.T) {
	t.Parallel()

	t.Run("no comment no passphrase", func(t *testing.T) {
		reply := decodeReply(t, ed25519Generate(`{}`))
		pemStr, pubLine, fp := assertValidReplyShape(t, reply)

		signer, err := ssh.ParsePrivateKey([]byte(pemStr))
		if err != nil {
			t.Fatalf("ssh.ParsePrivateKey failed: %v", err)
		}
		if signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
			t.Fatalf("key type = %q, want %q", signer.PublicKey().Type(), ssh.KeyAlgoED25519)
		}

		authPub, authComment, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine))
		if err != nil {
			t.Fatalf("ssh.ParseAuthorizedKey(%q) failed: %v", pubLine, err)
		}
		if gotFP := ssh.FingerprintSHA256(authPub); gotFP != fp {
			t.Fatalf("fingerprint = %q, want %q", fp, gotFP)
		}
		if !bytes.Equal(signer.PublicKey().Marshal(), authPub.Marshal()) {
			t.Fatalf("private key public half does not match public_key_openssh")
		}
		if authComment != "" {
			t.Fatalf("authorized_keys comment = %q, want empty", authComment)
		}
		if strings.HasSuffix(pubLine, " ") {
			t.Fatalf("public_key_openssh has trailing space when comment is empty: %q", pubLine)
		}
		if pemComment := parseOpenSSHUnencryptedComment(t, []byte(pemStr)); pemComment != "" {
			t.Fatalf("PEM comment = %q, want empty", pemComment)
		}
	})

	t.Run("with comment no passphrase", func(t *testing.T) {
		const wantComment = "tunn-app@iphone"
		reply := decodeReply(t, ed25519Generate(`{"comment":"`+wantComment+`"}`))
		pemStr, pubLine, fp := assertValidReplyShape(t, reply)

		signer, err := ssh.ParsePrivateKey([]byte(pemStr))
		if err != nil {
			t.Fatalf("ssh.ParsePrivateKey failed: %v", err)
		}
		authPub, authComment, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine))
		if err != nil {
			t.Fatalf("ssh.ParseAuthorizedKey(%q) failed: %v", pubLine, err)
		}
		if gotFP := ssh.FingerprintSHA256(authPub); gotFP != fp {
			t.Fatalf("fingerprint = %q, want %q", fp, gotFP)
		}
		if !bytes.Equal(signer.PublicKey().Marshal(), authPub.Marshal()) {
			t.Fatalf("private key public half does not match public_key_openssh")
		}
		if !strings.HasSuffix(pubLine, " "+wantComment) {
			t.Fatalf("public_key_openssh = %q, want suffix %q", pubLine, " "+wantComment)
		}
		if authComment != wantComment {
			t.Fatalf("authorized_keys comment = %q, want %q", authComment, wantComment)
		}
		if pemComment := parseOpenSSHUnencryptedComment(t, []byte(pemStr)); pemComment != wantComment {
			t.Fatalf("PEM comment = %q, want %q", pemComment, wantComment)
		}
	})

	t.Run("with comment and passphrase", func(t *testing.T) {
		const wantComment = "tunn-app@ipad"
		const pass = "correct-horse-battery-staple"
		reply := decodeReply(t, ed25519Generate(`{"comment":"`+wantComment+`","passphrase":"`+pass+`"}`))
		pemStr, pubLine, fp := assertValidReplyShape(t, reply)

		var missingErr *ssh.PassphraseMissingError
		if _, err := ssh.ParsePrivateKey([]byte(pemStr)); !errors.As(err, &missingErr) {
			t.Fatalf("ssh.ParsePrivateKey on encrypted key: err = %v, want PassphraseMissingError", err)
		}
		if _, err := ssh.ParseRawPrivateKeyWithPassphrase([]byte(pemStr), []byte("wrong-passphrase")); err == nil {
			t.Fatalf("ssh.ParseRawPrivateKeyWithPassphrase unexpectedly succeeded with wrong passphrase")
		}

		rawKey, err := ssh.ParseRawPrivateKeyWithPassphrase([]byte(pemStr), []byte(pass))
		if err != nil {
			t.Fatalf("ssh.ParseRawPrivateKeyWithPassphrase failed: %v", err)
		}
		if _, ok := rawKey.(*ed25519.PrivateKey); !ok {
			t.Fatalf("raw key type = %T, want *ed25519.PrivateKey", rawKey)
		}
		signer, err := ssh.NewSignerFromKey(rawKey)
		if err != nil {
			t.Fatalf("ssh.NewSignerFromKey failed: %v", err)
		}

		authPub, authComment, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine))
		if err != nil {
			t.Fatalf("ssh.ParseAuthorizedKey(%q) failed: %v", pubLine, err)
		}
		if gotFP := ssh.FingerprintSHA256(authPub); gotFP != fp {
			t.Fatalf("fingerprint = %q, want %q", fp, gotFP)
		}
		if !bytes.Equal(signer.PublicKey().Marshal(), authPub.Marshal()) {
			t.Fatalf("decrypted private key public half does not match public_key_openssh")
		}
		if !strings.HasSuffix(pubLine, " "+wantComment) || authComment != wantComment {
			t.Fatalf("public_key_openssh = %q (comment %q), want comment %q", pubLine, authComment, wantComment)
		}
	})
}

func TestEd25519GenerateDistinctKeys(t *testing.T) {
	t.Parallel()

	r1 := decodeReply(t, ed25519Generate(""))
	r2 := decodeReply(t, ed25519Generate(""))
	pem1, pub1, fp1 := assertValidReplyShape(t, r1)
	pem2, pub2, fp2 := assertValidReplyShape(t, r2)

	if pem1 == pem2 {
		t.Fatalf("two calls produced identical private_key_pem")
	}
	if pub1 == pub2 {
		t.Fatalf("two calls produced identical public_key_openssh")
	}
	if fp1 == fp2 {
		t.Fatalf("two calls produced identical fingerprint_sha256")
	}
}

func TestEd25519GenerateEmptyAndInvalidRequests(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"", "   ", "null", "{}"} {
		reply := decodeReply(t, ed25519Generate(raw))
		pemStr, pubLine, fp := assertValidReplyShape(t, reply)
		signer, err := ssh.ParsePrivateKey([]byte(pemStr))
		if err != nil {
			t.Fatalf("request %q: ssh.ParsePrivateKey failed: %v", raw, err)
		}
		authPub, authComment, _, _, err := ssh.ParseAuthorizedKey([]byte(pubLine))
		if err != nil {
			t.Fatalf("request %q: ssh.ParseAuthorizedKey failed: %v", raw, err)
		}
		if !bytes.Equal(signer.PublicKey().Marshal(), authPub.Marshal()) {
			t.Fatalf("request %q: public half mismatch", raw)
		}
		if ssh.FingerprintSHA256(authPub) != fp {
			t.Fatalf("request %q: fingerprint mismatch", raw)
		}
		if authComment != "" || strings.HasSuffix(pubLine, " ") {
			t.Fatalf("request %q: expected no comment, got %q", raw, pubLine)
		}
	}

	for _, bad := range []string{
		"{",
		"not json",
		"[]",
		"123",
		`"string"`,
		`{"comment":123}`,
		`{"passphrase":true}`,
		`{"comment":["a"]}`,
	} {
		reply := decodeReply(t, ed25519Generate(bad))
		errMsg, ok := reply["error"].(string)
		if !ok || errMsg == "" {
			t.Fatalf("request %q: reply = %v, want non-empty error string", bad, reply)
		}
		if len(reply) != 1 {
			t.Fatalf("request %q: error reply has %d fields, want only error: %v", bad, len(reply), reply)
		}
	}
}

func TestParseSingleAuthorizedKeyAndCallers(t *testing.T) {
	t.Parallel()

	keyPEM, pubLine1 := testKeyPEM(t)
	_, pubLine2 := testKeyPEM(t)

	// Valid single keys (plain, with comment, with surrounding whitespace).
	for _, raw := range []string{
		pubLine1,
		"  " + pubLine1 + "\n",
		pubLine1 + " user@workstation",
	} {
		pub, err := parseSingleAuthorizedKey(raw)
		if err != nil {
			t.Fatalf("parseSingleAuthorizedKey(%q): %v", raw, err)
		}
		if pub.Type() != ssh.KeyAlgoED25519 {
			t.Fatalf("parseSingleAuthorizedKey(%q) type = %q, want %q", raw, pub.Type(), ssh.KeyAlgoED25519)
		}
	}

	// Rejected inputs: empty, malformed, key options, and trailing / multi-key lines.
	invalidCases := map[string]string{
		"empty":          "",
		"whitespace":     "   \t\n",
		"malformed":      "not-a-valid-key",
		"option_from":    `from="127.0.0.1" ` + pubLine1,
		"option_no_pty":  "no-pty " + pubLine1,
		"multi_key_lf":   pubLine1 + "\n" + pubLine2,
		"multi_key_crlf": pubLine1 + "\r\n" + pubLine2,
	}
	for name, raw := range invalidCases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseSingleAuthorizedKey(raw); err == nil {
				t.Fatalf("parseSingleAuthorizedKey(%s) succeeded, want error", name)
			}
			// parseSSHHostKeys must preserve errSSHInvalidRequest %w wrapping.
			if _, err := parseSSHHostKeys([]string{raw}); !errors.Is(err, errSSHInvalidRequest) {
				t.Fatalf("parseSSHHostKeys(%s) err = %v, want errors.Is(errSSHInvalidRequest)", name, err)
			}
			// relayConfig must reject non-empty invalid/option/multi-key hostKeyLine.
			if strings.TrimSpace(raw) != "" {
				if _, err := relayConfig("127.0.0.1:2222", keyPEM, raw); err == nil {
					t.Fatalf("relayConfig(%s) succeeded, want error", name)
				}
			}
		})
	}
}
