package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

const (
	execPath           = "/v1/exec"
	ampPath            = "/v1/amp"
	execDomain         = "tunn.sh/exec/v1"
	execSigPrefix      = "ed25519="
	execTimestampHdr   = "X-Tunn-Timestamp"
	execSignatureHdr   = "X-Tunn-Signature"
	execExitCodeHeader = "X-Exit-Code"
	execTicketTTL      = 5 * time.Minute
	execMaxErrorBody   = 4 << 10
)

type execRequest struct {
	User   string   `json:"user"`
	RoomID string   `json:"room_id"`
	Ticket string   `json:"ticket,omitempty"`
	Args   []string `json:"args"`
}

func newExecHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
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

func signExecRequest(priv ed25519.PrivateKey, method, path, ts string, body []byte) string {
	sum := sha256.Sum256(body)
	canonical := execDomain + "\n" + method + "\n" + path + "\n" + ts + "\n" + hex.EncodeToString(sum[:])
	sig := ed25519.Sign(priv, []byte(canonical))
	return execSigPrefix + hex.EncodeToString(sig)
}

var errExecSignerUnavailable = errors.New("exec signer not initialized")

func (s *Server) buildExecRequest(ctx context.Context, upstream *url.URL, path string, payload any, forwardedFor string) (*http.Request, error) {
	if len(s.execSigner) != ed25519.PrivateKeySize {
		return nil, errExecSignerUnavailable
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	target := *upstream
	target.Path = path
	target.RawPath = ""
	target.RawQuery = ""
	target.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	if forwardedFor != "" {
		req.Header.Set("X-Forwarded-For", forwardedFor)
	}
	req.Header.Set(execTimestampHdr, ts)
	req.Header.Set(execSignatureHdr, signExecRequest(s.execSigner, http.MethodPost, path, ts, body))
	return req, nil
}

// ExecPublicKey returns the Ed25519 public key corresponding to the host key
// used to sign exec upstream requests, or nil if the host key is not Ed25519.
func (s *Server) ExecPublicKey() ed25519.PublicKey {
	if len(s.execSigner) != ed25519.PrivateKeySize {
		return nil
	}
	pub, _ := s.execSigner.Public().(ed25519.PublicKey)
	return append(ed25519.PublicKey(nil), pub...)
}

// handleExecSession serves sessions routed to a configured exec upstream for `<user>@<host>`.
func (s *Server) handleExecSession(sess ssh.Session, user string, upstream *ExecUpstream, res store.LookupResult, ok bool) {
	_ = sess.Exit(s.cmdExec(sess, user, upstream, sess.Command(), res, ok))
}

func (s *Server) cmdExec(sess ssh.Session, user string, upstream *ExecUpstream, args []string, res store.LookupResult, ok bool) int {
	if !ok || !res.IsDevice() {
		if !ok {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown key; run `%s` to create a room first, or use a device key\n", s.Public.SSH())
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is not a device key; run `%s` with a device key instead\n", s.Public.SSH())
		}
		return 1
	}

	if upstream.hasCap(ExecCapOIDC) && upstream.Issuer != "" {
		hasRule := false
		for _, r := range res.Room.OIDC {
			if r.Issuer == upstream.Issuer && len(r.Claims) == 0 {
				hasRule = true
				break
			}
		}
		if !hasRule {
			if err := s.Mesh.EnsureOIDCRule(res.Room.ID, store.OIDCRule{
				Name:   user,
				Issuer: upstream.Issuer,
				Added:  time.Now().UTC(),
			}); err != nil {
				slog.Warn("exec oidc auto-bind failed", "user", user, "room", res.Room.ID, "issuer", upstream.Issuer, "err", err)
				fmt.Fprintf(sess.Stderr(), "tunn.sh: failed to bind %s OIDC trust rule\n", user)
				return 1
			}
		}
	}

	if args == nil {
		args = []string{}
	}
	var ticket string
	if upstream.Ticket {
		var err error
		ticket, err = s.mintTicket(res.Room.ID, res.Room.Rev, user, execTicketTTL)
		if err != nil {
			slog.Warn("exec ticket mint failed", "user", user, "room", res.Room.ID, "err", err)
			fmt.Fprintln(sess.Stderr(), "tunn.sh: failed to mint enrollment ticket")
			return 1
		}
	}
	payload := execRequest{
		User:   user,
		RoomID: res.Room.ID,
		Ticket: ticket,
		Args:   args,
	}
	req, err := s.buildExecRequest(sess.Context(), upstream.URL, execPath, payload, clientIP(sess.RemoteAddr()))
	if err != nil {
		if errors.Is(err, errExecSignerUnavailable) {
			slog.Warn("exec signer not initialized", "user", user, "room", res.Room.ID)
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %s service unavailable\n", user)
			return 1
		}
		slog.Warn("exec request build failed", "user", user, "err", err)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: failed to build %s request\n", user)
		return 1
	}

	resp, err := s.execClient.Do(req)
	if err != nil {
		slog.Warn("exec upstream request failed", "user", user, "room", res.Room.ID, "err", err)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %s service unavailable\n", user)
		return 1
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		if _, err := io.Copy(sess, resp.Body); err != nil {
			slog.Warn("exec upstream stream interrupted", "user", user, "room", res.Room.ID, "err", err)
			if sess.Context().Err() == nil {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: %s stream interrupted\n", user)
			}
			return 1
		}
		if raw := strings.TrimSpace(resp.Trailer.Get(execExitCodeHeader)); raw != "" {
			if code, err := strconv.Atoi(raw); err == nil {
				return code
			}
		}
		return 0
	case http.StatusBadRequest:
		_, _ = io.Copy(sess.Stderr(), io.LimitReader(resp.Body, execMaxErrorBody))
		return 2
	default:
		_, _ = io.Copy(sess.Stderr(), io.LimitReader(resp.Body, execMaxErrorBody))
		return 1
	}
}
