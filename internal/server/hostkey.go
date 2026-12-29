package server

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"os"

	gossh "golang.org/x/crypto/ssh"
)

const exposeHostHKDFInfo = "tunn.sh/expose-host/v1"

type hostKeyMaterial struct {
	exposeHostKey []byte
	execSigner    ed25519.PrivateKey
}

// loadHostKeyMaterial derives a domain-separated 32-byte HKDF-SHA256
// exposeHostKey from the SSH host private key (for HMAC-derived public expose
// hostnames so every edge sharing the same host key derives identical labels)
// and, when the host key is Ed25519, returns the private key for signing exec
// upstream requests.
func loadHostKeyMaterial(cfg Config) (hostKeyMaterial, error) {
	switch {
	case len(cfg.HostKeyPEM) > 0:
		return hostKeyMaterialFromPEM(cfg.HostKeyPEM)
	case cfg.HostKeyPath != "":
		pemBytes, err := os.ReadFile(cfg.HostKeyPath)
		if err != nil {
			return hostKeyMaterial{}, fmt.Errorf("read host key: %w", err)
		}
		return hostKeyMaterialFromPEM(pemBytes)
	default:
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return hostKeyMaterial{}, fmt.Errorf("generate ephemeral host key: %w", err)
		}
		return deriveHostKeyMaterial(priv.Seed(), priv)
	}
}

func hostKeyMaterialFromPEM(pemBytes []byte) (hostKeyMaterial, error) {
	raw, err := gossh.ParseRawPrivateKey(pemBytes)
	if err != nil {
		return hostKeyMaterial{}, fmt.Errorf("parse host private key: %w", err)
	}
	var (
		ikm        []byte
		execSigner ed25519.PrivateKey
	)
	switch k := raw.(type) {
	case ed25519.PrivateKey:
		ikm = k.Seed()
		execSigner = append(ed25519.PrivateKey(nil), k...)
	case *ed25519.PrivateKey:
		ikm = k.Seed()
		execSigner = append(ed25519.PrivateKey(nil), (*k)...)
	default:
		ikm, err = x509.MarshalPKCS8PrivateKey(raw)
		if err != nil {
			return hostKeyMaterial{}, fmt.Errorf("marshal host private key: %w", err)
		}
	}
	return deriveHostKeyMaterial(ikm, execSigner)
}

func deriveHostKeyMaterial(ikm []byte, execSigner ed25519.PrivateKey) (hostKeyMaterial, error) {
	ek, err := hkdf.Key(sha256.New, ikm, nil, exposeHostHKDFInfo, 32)
	if err != nil {
		return hostKeyMaterial{}, fmt.Errorf("derive expose host key: %w", err)
	}
	return hostKeyMaterial{
		exposeHostKey: ek,
		execSigner:    execSigner,
	}, nil
}
