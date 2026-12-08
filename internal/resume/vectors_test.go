package resume

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

// update rewrites testdata/resume/vectors.json; run `go test ./internal/resume -update`.
var update = flag.Bool("update", false, "rewrite testdata/resume/vectors.json")

const vectorsPath = "../../testdata/resume/vectors.json"

// vectors is the wire contract both ends must agree on byte for byte: the Go
// engine here and the TypeScript tunnres! client in web/app. web/app's vitest
// suite reads the same file, so a change to either side that breaks the other
// fails one of the two tests.
type vectors struct {
	Magic      string           `json:"magic"`
	Version    int              `json:"version"`
	FrameTypes map[string]int   `json:"frame_types"`
	Reasons    map[string]int   `json:"reasons"`
	Sizes      map[string]int   `json:"sizes"`
	Case       vectorsHandshake `json:"case"`
}

type vectorsHandshake struct {
	SID      string            `json:"sid"`
	Secret   string            `json:"secret"`
	Nonce    string            `json:"nonce"`
	PeerRecv uint64            `json:"peer_recv"`
	AuthMAC  string            `json:"auth_mac"`
	Frames   map[string]string `json:"frames"`
}

// frameHex encodes one framed message (type + big-endian length + payload).
func frameHex(t *testing.T, typ byte, payload []byte) string {
	t.Helper()
	var b bytes.Buffer
	if err := writeFrame(&b, typ, payload); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b.Bytes())
}

func buildVectors(t *testing.T) vectors {
	t.Helper()

	sidBytes := make([]byte, SidLen)
	for i := range sidBytes {
		sidBytes[i] = byte(i + 1)
	}
	secret := make([]byte, SecretLen)
	for i := range secret {
		secret[i] = byte(0xa0 + i)
	}
	nonce := make([]byte, NonceLen)
	for i := range nonce {
		nonce[i] = byte(0x40 + i)
	}
	peerRecv := uint64(0x0000000000001000)

	openPayload := append(append([]byte(nil), sidBytes...), secret...)
	reattachPayload := append([]byte(nil), sidBytes...)
	var off [8]byte
	binary.BigEndian.PutUint64(off[:], peerRecv)
	reattachPayload = append(reattachPayload, off[:]...)

	var okPayload [8]byte
	binary.BigEndian.PutUint64(okPayload[:], 0x2000)

	return vectors{
		Magic:   hex.EncodeToString(Magic[:]),
		Version: int(Version),
		FrameTypes: map[string]int{
			"open":      int(frameOpen),
			"reattach":  int(frameReattach),
			"challenge": int(frameChallenge),
			"auth":      int(frameAuth),
			"ok":        int(frameOK),
			"invalid":   int(frameInvalid),
			"data":      int(frameData),
			"ping":      int(framePing),
			"pong":      int(framePong),
			"close":     int(frameClose),
		},
		Reasons: map[string]int{
			"bad_frame":   int(codeBadFrame),
			"unknown_sid": int(codeUnknownSid),
			"auth_fail":   int(codeAuthFail),
			"unrecov":     int(codeUnrecov),
			"full":        int(codeFull),
			"busy":        int(codeBusy),
			"closed":      int(codeClosed),
		},
		Sizes: map[string]int{
			"sid":    SidLen,
			"secret": SecretLen,
			"nonce":  NonceLen,
			"hmac":   HMACLen,
		},
		Case: vectorsHandshake{
			SID:      hex.EncodeToString(sidBytes),
			Secret:   hex.EncodeToString(secret),
			Nonce:    hex.EncodeToString(nonce),
			PeerRecv: peerRecv,
			AuthMAC:  hex.EncodeToString(authMAC(secret, nonce, sidBytes, peerRecv)),
			Frames: map[string]string{
				"open":      frameHex(t, frameOpen, openPayload),
				"reattach":  frameHex(t, frameReattach, reattachPayload),
				"challenge": frameHex(t, frameChallenge, nonce),
				"auth":      frameHex(t, frameAuth, authMAC(secret, nonce, sidBytes, peerRecv)),
				"ok":        frameHex(t, frameOK, okPayload[:]),
				"invalid":   frameHex(t, frameInvalid, []byte{codeBusy}),
				"data":      frameHex(t, frameData, []byte("hello tunn")),
				"ping":      frameHex(t, framePing, nil),
				"pong":      frameHex(t, framePong, nil),
				"close":     frameHex(t, frameClose, nil),
			},
		},
	}
}

// TestVectors keeps testdata/resume/vectors.json in sync with the Go engine, so
// the TypeScript client can be checked against the same, single source of truth.
func TestVectors(t *testing.T) {
	v := buildVectors(t)
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.MkdirAll(filepath.Dir(vectorsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/resume -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("vectors changed; if intended, run go test ./internal/resume -update and update web/app")
	}
}

// TestVectorsRoundTrip decodes the recorded handshake frames back through the
// engine's own reader, so the vectors cannot drift from readFrame either.
func TestVectorsRoundTrip(t *testing.T) {
	t.Parallel()
	v := buildVectors(t)
	for name, h := range v.Case.Frames {
		raw, err := hex.DecodeString(h)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, _, err := readFrame(bytes.NewReader(raw)); err != nil {
			t.Fatalf("%s: readFrame: %v", name, err)
		}
	}
}
