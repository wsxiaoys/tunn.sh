package tnet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"

	"tunn.sh/internal/naming"
)

// roomInfoPayload mirrors internal/server's infoOutput wire shape without
// importing internal/server.
type roomInfoPayload struct {
	Room  string `json:"room"`
	Self  string `json:"self"`
	Nodes []Node `json:"nodes"`
}

// parseTunnAddr parses a "<node>.tunn[:port]" address into its validated node
// name and numeric port string (defaulting to "22" when omitted).
func parseTunnAddr(addr string) (node, port string, err error) {
	if addr == "" {
		return "", "", errors.New("tnet: empty address")
	}

	var host, portStr string
	if strings.Contains(addr, ":") {
		h, p, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			return "", "", fmt.Errorf("tnet: invalid address %q: %w", addr, splitErr)
		}
		if p == "" {
			return "", "", fmt.Errorf("tnet: empty port in %q", addr)
		}
		host = h
		portStr = p
	} else {
		host = addr
		portStr = "22"
	}

	pNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || pNum == 0 {
		return "", "", fmt.Errorf("tnet: invalid port %q", portStr)
	}
	port = strconv.FormatUint(pNum, 10)

	normHost := strings.TrimSuffix(strings.ToLower(host), ".")
	if !strings.HasSuffix(normHost, naming.TargetSuffix) {
		return "", "", ErrNonTunnAddress
	}
	node = strings.TrimSuffix(normHost, naming.TargetSuffix)
	if !naming.ValidName(node) {
		return "", "", fmt.Errorf("tnet: invalid node name %q", node)
	}
	return node, port, nil
}

// parseRoomInfo scans raw `info --json` stdout lines in reverse and returns
// the last line that unmarshals to a valid room snapshot (non-empty "room"),
// skipping banners and any trailing non-room JSON objects.
func parseRoomInfo(raw []byte) (roomInfoPayload, error) {
	lines := bytes.Split(raw, []byte{'\n'})
	var lastErr error
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := bytes.TrimSpace(lines[i])
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var payload roomInfoPayload
		if err := json.Unmarshal(trimmed, &payload); err != nil {
			lastErr = fmt.Errorf("tnet: parse room info: %w", err)
			continue
		}
		if payload.Room == "" {
			lastErr = errors.New("tnet: parse room info: missing \"room\"")
			continue
		}
		if payload.Nodes == nil {
			payload.Nodes = []Node{}
		}
		return payload, nil
	}
	if lastErr != nil {
		return roomInfoPayload{}, lastErr
	}
	return roomInfoPayload{}, errors.New("tnet: no JSON object in room info output")
}

// logfWriter adapts a line-oriented logf callback into an io.Writer without
// spawning any background goroutines.
type logfWriter struct {
	mu   sync.Mutex
	logf func(format string, args ...any)
	buf  bytes.Buffer
}

func (w *logfWriter) Write(p []byte) (int, error) {
	var lines []string
	w.mu.Lock()
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(string(data[:idx]), "\r")
		w.buf.Next(idx + 1)
		if line != "" && w.logf != nil {
			lines = append(lines, line)
		}
	}
	logf := w.logf
	w.mu.Unlock()

	for _, line := range lines {
		logf("%s", line)
	}
	return len(p), nil
}

func (w *logfWriter) Flush() {
	w.mu.Lock()
	if w.buf.Len() == 0 {
		w.mu.Unlock()
		return
	}
	line := strings.TrimRight(w.buf.String(), "\r\n")
	w.buf.Reset()
	logf := w.logf
	w.mu.Unlock()

	if line != "" && logf != nil {
		logf("%s", line)
	}
}
