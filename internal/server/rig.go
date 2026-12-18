package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

const (
	rigUser           = "rig"
	rigExecPath       = "/v1/exec"
	rigExecDomain     = "tunn.sh/rig-exec/v1"
	rigSigPrefix      = "ed25519="
	rigTimestampHdr   = "X-Tunn-Timestamp"
	rigSignatureHdr   = "X-Tunn-Signature"
	rigExitCodeHeader = "X-Exit-Code"
	rigTicketTTL      = 5 * time.Minute
)

type rigExecRequest struct {
	RoomID string   `json:"room_id"`
	Ticket string   `json:"ticket,omitempty"`
	Args   []string `json:"args"`
}

func newRigHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func signRigRequest(priv ed25519.PrivateKey, method, path, ts string, body []byte) string {
	sum := sha256.Sum256(body)
	canonical := rigExecDomain + "\n" + method + "\n" + path + "\n" + ts + "\n" + hex.EncodeToString(sum[:])
	sig := ed25519.Sign(priv, []byte(canonical))
	return rigSigPrefix + hex.EncodeToString(sig)
}

// RigPublicKey returns the Ed25519 public key corresponding to the host key
// used to sign rig upstream requests, or nil if the host key is not Ed25519.
func (s *Server) RigPublicKey() ed25519.PublicKey {
	if len(s.rigSigner) != ed25519.PrivateKeySize {
		return nil
	}
	pub, _ := s.rigSigner.Public().(ed25519.PublicKey)
	return append(ed25519.PublicKey(nil), pub...)
}

// handleRigSession serves sessions for `rig@<host>`.
func (s *Server) handleRigSession(sess ssh.Session, res store.LookupResult, ok bool) {
	if s.rigUpstream == nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: rig is not configured on this server%s", sessionNewline(sess))
		_ = sess.Exit(1)
		return
	}
	_ = sess.Exit(s.cmdRig(sess, sess.Command(), res, ok))
}

func (s *Server) cmdRig(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if !ok || !res.IsDevice() || res.Device.Kind != store.KindSSH {
		if !ok {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown key; run `%s` to create a room first, or use an ssh device key\n", s.Public.SSH())
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is not an ssh device key; run `%s` with an ssh device key instead\n", s.Public.SSH())
		}
		return 1
	}

	if args == nil {
		args = []string{}
	}
	ticket, err := s.mintTicket(res.Room.ID, res.Room.Rev, rigTicketTTL)
	if err != nil {
		slog.Warn("rig ticket mint failed", "room", res.Room.ID, "err", err)
		fmt.Fprintln(sess.Stderr(), "tunn.sh: failed to mint enrollment ticket")
		return 1
	}
	payload := rigExecRequest{
		RoomID: res.Room.ID,
		Ticket: ticket,
		Args:   args,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("rig request marshal failed", "err", err)
		fmt.Fprintln(sess.Stderr(), "tunn.sh: failed to encode rig request")
		return 1
	}

	target := *s.rigUpstream
	target.Path = rigExecPath
	target.RawPath = ""
	target.RawQuery = ""
	target.Fragment = ""

	req, err := http.NewRequestWithContext(sess.Context(), http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		slog.Warn("rig request build failed", "err", err)
		fmt.Fprintln(sess.Stderr(), "tunn.sh: failed to build rig request")
		return 1
	}
	if len(s.rigSigner) != ed25519.PrivateKeySize {
		slog.Warn("rig signer not initialized", "room", res.Room.ID)
		fmt.Fprintln(sess.Stderr(), "tunn.sh: rig service unavailable")
		return 1
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	if ip := clientIP(sess.RemoteAddr()); ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}
	req.Header.Set(rigTimestampHdr, ts)
	req.Header.Set(rigSignatureHdr, signRigRequest(s.rigSigner, http.MethodPost, rigExecPath, ts, body))

	resp, err := s.rigClient.Do(req)
	if err != nil {
		slog.Warn("rig upstream request failed", "room", res.Room.ID, "err", err)
		fmt.Fprintln(sess.Stderr(), "tunn.sh: rig service unavailable")
		return 1
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		if _, err := io.Copy(sess, resp.Body); err != nil {
			slog.Warn("rig upstream stream interrupted", "room", res.Room.ID, "err", err)
			if sess.Context().Err() == nil {
				fmt.Fprintln(sess.Stderr(), "tunn.sh: rig stream interrupted")
			}
			return 1
		}
		if raw := strings.TrimSpace(resp.Trailer.Get(rigExitCodeHeader)); raw != "" {
			if code, err := strconv.Atoi(raw); err == nil {
				return code
			}
		}
		return 0
	case http.StatusBadRequest:
		_, _ = io.Copy(sess.Stderr(), resp.Body)
		return 2
	default:
		_, _ = io.Copy(sess.Stderr(), resp.Body)
		return 1
	}
}
