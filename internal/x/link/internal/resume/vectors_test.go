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

// update rewrites testdata/resume/vectors.json; run `go test ./internal/x/link/internal/resume -update`.
var update = flag.Bool("update", false, "rewrite testdata/resume/vectors.json")

const vectorsPath = "../../../../../testdata/resume/vectors.json"

// vectors records the tunnres! wire contract the resume engine must keep byte
// for byte: the handshake and every frame encoding exchanged between a node and
// a caller. A change to the engine that alters any of these must be reflected
// here (`-update`), or this test fails.
type vectors struct {
	Magic      string           `json:"magic"`
	Version    int              `json:"version"`
	FrameTypes map[string]int   `json:"frame_types"`
	Reasons    map[string]int   `json:"reasons"`
	Sizes      map[string]int   `json:"sizes"`
	Case       vectorsHandshake `json:"case"`
}

type vectorsHandshake struct {
	SID         string            `json:"sid"`
	Secret      string            `json:"secret"`
	Epoch       uint64            `json:"epoch"`
	PeerRecv    uint64            `json:"peer_recv"`
	ReattachMAC string            `json:"reattach_mac"`
	Frames      map[string]string `json:"frames"`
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
	epoch := uint64(1)
	peerRecv := uint64(0x0000000000001000)
	mac := reattachMAC(secret, sidBytes, epoch, peerRecv)

	var sid SID
	copy(sid[:], sidBytes)
	openPayload := encodeOpenPayload(sid, secret, DefaultClientMaxBackup)
	reattachPayload := make([]byte, reattachPayloadLen)
	copy(reattachPayload[:SidLen], sidBytes)
	binary.BigEndian.PutUint64(reattachPayload[SidLen:SidLen+8], epoch)
	binary.BigEndian.PutUint64(reattachPayload[SidLen+8:SidLen+16], peerRecv)
	copy(reattachPayload[SidLen+16:], mac)

	okPayload := encodeOKPayload(0x2000, DefaultServerMaxBackup)
	var ackPayload [ackPayloadLen]byte
	binary.BigEndian.PutUint64(ackPayload[:], 0x3000)

	return vectors{
		Magic:   hex.EncodeToString(Magic[:]),
		Version: int(Version),
		FrameTypes: map[string]int{
			"open":     int(frameOpen),
			"reattach": int(frameReattach),
			"ok":       int(frameOK),
			"invalid":  int(frameInvalid),
			"data":     int(frameData),
			"ping":     int(framePing),
			"pong":     int(framePong),
			"close":    int(frameClose),
			"ack":      int(frameAck),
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
			"hmac":   HMACLen,
		},
		Case: vectorsHandshake{
			SID:         hex.EncodeToString(sidBytes),
			Secret:      hex.EncodeToString(secret),
			Epoch:       epoch,
			PeerRecv:    peerRecv,
			ReattachMAC: hex.EncodeToString(mac),
			Frames: map[string]string{
				"open":     frameHex(t, frameOpen, openPayload),
				"reattach": frameHex(t, frameReattach, reattachPayload),
				"ok":       frameHex(t, frameOK, okPayload[:]),
				"invalid":  frameHex(t, frameInvalid, []byte{codeBusy}),
				"data":     frameHex(t, frameData, []byte("hello tunn")),
				"ping":     frameHex(t, framePing, nil),
				"pong":     frameHex(t, framePong, nil),
				"close":    frameHex(t, frameClose, nil),
				"ack":      frameHex(t, frameAck, ackPayload[:]),
			},
		},
	}
}

// TestVectors keeps testdata/resume/vectors.json in sync with the Go engine as
// a wire-format compatibility golden for internal/x/link/internal/resume.
func TestVectors(t *testing.T) {
	t.Parallel()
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
		t.Fatalf("%v (run go test ./internal/x/link/internal/resume -update)", err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("vectors changed; if intended, run go test ./internal/x/link/internal/resume -update")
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
