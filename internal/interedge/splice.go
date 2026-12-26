package interedge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// A splice is one yamux stream on an inter-edge session. The
// caller's edge (A) opens it and writes one Open line; the holding edge (B)
// re-checks the grant against its own store, opens the node stream
// and answers one Result line. Only on ResultOK does A accept the caller's
// channel; after the two lines neither edge parses a byte.

// KindExposeHTTP is the Open.Kind used to forward a public expose HTTP/WS/SSE
// request from the ingress edge to the edge holding the active expose route
// (Target carries the normalized host label).
const KindExposeHTTP = "expose-http"

// Open is the first line A writes on a splice stream: which node, for which
// caller, in which room, and the stream kind (e.g. proto.StreamSSH or
// KindExposeHTTP).
type Open struct {
	Room   string `json:"room"`
	Target string `json:"target"` // the node's member key, or host label for KindExposeHTTP
	Kind   string `json:"kind"`
	Caller string `json:"caller"` // the caller's member key, re-checked by B
}

// Results B answers to an Open.
const (
	ResultOK             = "ok"               // the node stream is open; raw bytes follow both ways
	ResultOffline        = "offline"          // B does not hold the node (a stale lease)
	ResultUnsupported    = "unsupported"      // the node does not serve the kind
	ResultDenied         = "denied"           // B's store does not allow the caller on the node
	ResultUnavailable    = "unavailable"      // B could not read its store: no answer about the caller
	ResultTooManyStreams = "too-many-streams" // the node is at its concurrent data stream limit
)

// OpenTimeout bounds the open exchange: reading the Open line on B, and
// waiting for the Result on A.
const OpenTimeout = 10 * time.Second

// maxLine bounds an Open or Result line. Member keys are authorized_keys
// lines, so an RSA caller and target take most of it.
const maxLine = 8192

// WriteOpen writes o as one line.
func WriteOpen(w io.Writer, o Open) error {
	b, _ := json.Marshal(o)
	_, err := w.Write(append(b, '\n'))
	return err
}

// ReadOpen reads an Open line from r without consuming anything after it.
func ReadOpen(r io.Reader) (Open, error) {
	line, err := readLine(r)
	if err != nil {
		return Open{}, err
	}
	var o Open
	if err := json.Unmarshal(line, &o); err != nil {
		return Open{}, fmt.Errorf("splice open: %w", err)
	}
	return o, nil
}

// WriteResult writes one of the Result* words as a line.
func WriteResult(w io.Writer, result string) error {
	_, err := io.WriteString(w, result+"\n")
	return err
}

// ReadResult reads a Result line from r without consuming anything after it.
func ReadResult(r io.Reader) (string, error) {
	line, err := readLine(r)
	if err != nil {
		return "", err
	}
	switch s := string(line); s {
	case ResultOK, ResultOffline, ResultUnsupported, ResultDenied, ResultUnavailable, ResultTooManyStreams:
		return s, nil
	default:
		return "", fmt.Errorf("splice: unknown result %q", s)
	}
}

// readLine reads one line byte by byte, so the bytes that follow it stay in
// r for the relay.
func readLine(r io.Reader) ([]byte, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, fmt.Errorf("splice: %w", err)
		}
		if b[0] == '\n' {
			return line, nil
		}
		if len(line) >= maxLine {
			return nil, errors.New("splice: line too long")
		}
		line = append(line, b[0])
	}
}
