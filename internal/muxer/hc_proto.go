package muxer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	hcProtoGeneration = 1
	hcMaxFramePayload = 16 * 1024 * 1024

	hcFrameData           uint8 = 0
	hcFrameCredit         uint8 = 1
	hcFrameClose          uint8 = 2
	hcFrameResize         uint8 = 3
	hcFrameFocus          uint8 = 4
	hcFrameFacts          uint8 = 5
	hcFrameAutomaticInput uint8 = 6
	hcFrameSizeControl    uint8 = 7

	hcAttachHistoryLines = 2000
	hcWriteChunkBytes    = 64 * 1024
	hcCreditBatchBytes   = 32 * 1024
	hcLiveBufMaxBytes    = 4 * 1024 * 1024
	hcEarlyFrameCap      = 256

	hcRPCTimeout   = 10 * time.Second
	hcCloseTimeout = 500 * time.Millisecond

	hcInitSyncQuietGap = 40 * time.Millisecond
	hcInitSyncHardCap  = 400 * time.Millisecond

	hcInitSyncPending uint8 = 0
	hcInitSyncActive  uint8 = 1
	hcInitSyncDone    uint8 = 2
)

// hcRPCError is a JSON-RPC 2.0 error returned by herdr-core.
type hcRPCError struct {
	Method  string
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
	Raw     string          `json:"-"`
}

func (e *hcRPCError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("hc: %s: %s (code %d)", e.Method, e.Message, e.Code)
	}
	return fmt.Sprintf("hc: %s: %s", e.Method, e.Raw)
}

func parseHCRPCError(method string, raw json.RawMessage) error {
	e := &hcRPCError{Method: method, Raw: string(raw)}
	_ = json.Unmarshal(raw, e)
	return e
}

// hcSocketPath resolves the local herdr-core Unix socket following hc's
// documented endpoint order:
//  1. $HC_SOCKET when non-empty (returned directly).
//  2. $XDG_RUNTIME_DIR/herdr-core/<sess>.sock
//  3. /run/user/<uid>/herdr-core/<sess>.sock
//  4. $XDG_STATE_HOME/herdr-core/<sess>/<sess>.sock (or $HOME/.local/state/...)
//
// where <sess> is $HC_SESSION or "default".
func hcSocketPath() (string, error) {
	if raw := strings.TrimSpace(envLookup("HC_SOCKET")); raw != "" {
		return raw, nil
	}
	sess := firstNonEmpty(strings.TrimSpace(envLookup("HC_SESSION")), "default")
	sockName := sess + ".sock"

	var candidates []string
	if xdg := envLookup("XDG_RUNTIME_DIR"); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "herdr-core", sockName))
	}
	candidates = append(candidates, fmt.Sprintf("/run/user/%d/herdr-core/%s", os.Getuid(), sockName))
	if state := envLookup("XDG_STATE_HOME"); state != "" {
		candidates = append(candidates, filepath.Join(state, "herdr-core", sess, sockName))
	} else if home := envLookup("HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "state", "herdr-core", sess, sockName))
	}

	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.Mode()&os.ModeSocket != 0 {
			return p, nil
		}
	}
	return "", errors.New("hc: no local server socket found")
}

// hcEnsureSocket returns the local hc socket path, starting the core once via
// `hc server start` when no socket exists yet and HC_SOCKET is unset.
func hcEnsureSocket(ctx context.Context) (string, error) {
	if sock, err := hcSocketPath(); err == nil {
		return sock, nil
	} else if strings.TrimSpace(envLookup("HC_SOCKET")) != "" {
		return "", err
	}
	if err := runMuxer(ctx, "hc", "server", "start"); err != nil {
		return "", err
	}
	return hcSocketPath()
}

// hcWriteFrame writes one framed herdr-core message:
// [channel u32 LE][kind u8][len u32 LE][payload].
func hcWriteFrame(w io.Writer, channel uint32, kind uint8, payload []byte) error {
	if len(payload) > hcMaxFramePayload {
		return fmt.Errorf("hc: frame payload %d exceeds limit %d", len(payload), hcMaxFramePayload)
	}
	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[0:4], channel)
	hdr[4] = kind
	binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(payload)))
	if len(payload) == 0 {
		_, err := w.Write(hdr[:])
		return err
	}
	// Combine header and small payloads into a single write so the peer never
	// sees an unnecessary split syscall on the Unix socket.
	if len(payload) <= 64*1024 {
		buf := make([]byte, 9+len(payload))
		copy(buf[:9], hdr[:])
		copy(buf[9:], payload)
		_, err := w.Write(buf)
		return err
	}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// hcReadFrame reads one framed herdr-core message from r.
func hcReadFrame(r io.Reader) (channel uint32, kind uint8, payload []byte, err error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	channel = binary.LittleEndian.Uint32(hdr[0:4])
	kind = hdr[4]
	length := binary.LittleEndian.Uint32(hdr[5:9])
	if length > hcMaxFramePayload {
		return 0, 0, nil, fmt.Errorf("hc: frame payload %d exceeds limit %d", length, hcMaxFramePayload)
	}
	if length == 0 {
		return channel, kind, nil, nil
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return channel, kind, payload, nil
}

type hcFrame struct {
	kind    uint8
	payload []byte
}

func normalizeJSONRPCID(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s, true
	}
	var u uint64
	if json.Unmarshal(trimmed, &u) == nil {
		return strconv.FormatUint(u, 10), true
	}
	return string(trimmed), true
}
