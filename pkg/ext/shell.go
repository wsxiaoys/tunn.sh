package ext

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	// ShellUpgrade is the HTTP Upgrade token used on POST /_shell.
	ShellUpgrade = "tunn-shell"

	// FrameData carries raw bidirectional terminal bytes over an upgraded /_shell stream.
	FrameData byte = 0x00

	// FrameCtrl carries JSON ShellCtrl messages over an upgraded /_shell stream.
	FrameCtrl byte = 0x01

	// MaxFrameLen bounds a single /_shell frame payload (1 MiB, within the 24-bit header).
	MaxFrameLen = 1 << 20

	maxDataWriteChunk = 64 * 1024
)

// ShellCtrl operation names.
const (
	ShellCtrlOpReq   = "req"
	ShellCtrlOpReply = "reply"
	ShellCtrlOpExit  = "exit"
)

// ShellRequest is the JSON request body sent by the host on POST /_shell.
type ShellRequest struct {
	Term          string            `json:"term,omitempty"`
	Cols          uint32            `json:"cols"`
	Rows          uint32            `json:"rows"`
	Width         uint32            `json:"width,omitempty"`
	Height        uint32            `json:"height,omitempty"`
	SSHClient     string            `json:"ssh_client,omitempty"`
	SSHConnection string            `json:"ssh_connection,omitempty"`
	TunnEnv       map[string]string `json:"tunn_env,omitempty"`
	Env           []string          `json:"env,omitempty"`
}

// ShellCtrl is a JSON control frame carried in FrameCtrl (0x01) messages.
type ShellCtrl struct {
	Op         string `json:"op"`
	ID         uint64 `json:"id,omitempty"`
	Type       string `json:"type,omitempty"`
	PayloadB64 string `json:"payload_b64,omitempty"`
	WantReply  bool   `json:"want_reply,omitempty"`
	OK         bool   `json:"ok,omitempty"`
	Code       int    `json:"code,omitempty"`
}

// ShellStream speaks the 4-byte-header [type:1][len:3] big-endian binary
// framing protocol over an upgraded POST /_shell yamux stream.
// WriteData and WriteCtrl are safe for concurrent use; ReadFrame must be called
// sequentially by a single reader goroutine.
type ShellStream struct {
	rwc     io.ReadWriteCloser
	r       io.Reader
	writeMu sync.Mutex
}

// NewShellStream wraps an upgraded stream (and optional buffered reader from
// HTTP handshake parsing) in a ShellStream.
func NewShellStream(rwc io.ReadWriteCloser, br *bufio.Reader) *ShellStream {
	var r io.Reader = rwc
	if br != nil && br.Buffered() > 0 {
		r = io.MultiReader(io.LimitReader(br, int64(br.Buffered())), rwc)
	}
	return &ShellStream{rwc: rwc, r: r}
}

// WriteFrame writes a single framed message with header [frameType:1][len:3].
func (s *ShellStream) WriteFrame(frameType byte, payload []byte) error {
	if len(payload) > MaxFrameLen {
		return fmt.Errorf("ext: shell frame length %d exceeds max %d", len(payload), MaxFrameLen)
	}
	var hdr [4]byte
	hdr[0] = frameType
	n := len(payload)
	hdr[1] = byte(n >> 16)
	hdr[2] = byte(n >> 8)
	hdr[3] = byte(n)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.rwc.Write(hdr[:]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := s.rwc.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// WriteData writes raw terminal bytes as one or more FrameData frames.
func (s *ShellStream) WriteData(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxDataWriteChunk {
			chunk = p[:maxDataWriteChunk]
		}
		if err := s.WriteFrame(FrameData, chunk); err != nil {
			return err
		}
		p = p[len(chunk):]
	}
	return nil
}

// WriteCtrl encodes ctrl as JSON and writes it as a FrameCtrl frame.
func (s *ShellStream) WriteCtrl(ctrl ShellCtrl) error {
	b, err := json.Marshal(ctrl)
	if err != nil {
		return err
	}
	return s.WriteFrame(FrameCtrl, b)
}

// ReadFrame reads the next frame from the stream.
func (s *ShellStream) ReadFrame() (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(s.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	frameType := hdr[0]
	n := int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3])
	if n > MaxFrameLen {
		return 0, nil, fmt.Errorf("ext: shell frame length %d exceeds max %d", n, MaxFrameLen)
	}
	if frameType != FrameData && frameType != FrameCtrl {
		return 0, nil, fmt.Errorf("ext: unknown shell frame type 0x%02x", frameType)
	}
	if n == 0 {
		return frameType, nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(s.r, buf); err != nil {
		return 0, nil, err
	}
	return frameType, buf, nil
}

// DecodeCtrl parses a FrameCtrl payload into a ShellCtrl struct.
func DecodeCtrl(payload []byte) (ShellCtrl, error) {
	if len(payload) == 0 {
		return ShellCtrl{}, errors.New("ext: empty shell ctrl frame")
	}
	var c ShellCtrl
	if err := json.Unmarshal(payload, &c); err != nil {
		return ShellCtrl{}, err
	}
	return c, nil
}

// Close closes the underlying stream.
func (s *ShellStream) Close() error {
	if s == nil || s.rwc == nil {
		return nil
	}
	return s.rwc.Close()
}
