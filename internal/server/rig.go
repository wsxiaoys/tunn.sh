package server

import (
	"bytes"
	"crypto/hmac"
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
	rigExecPath       = "/v1/ssh/exec"
	rigTimestampHdr   = "X-Tunn-Timestamp"
	rigSignatureHdr   = "X-Tunn-Signature"
	rigExitCodeHeader = "X-Exit-Code"
	rigTicketTTL      = 5 * time.Minute
)

type rigExecRequest struct {
	RoomID   string   `json:"room_id"`
	CallerFP string   `json:"caller_fp"`
	CallerIP string   `json:"caller_ip"`
	Args     []string `json:"args"`
	Ticket   string   `json:"ticket,omitempty"`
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

func signRigRequest(secret, method, path, ts string, body []byte) string {
	sum := sha256.Sum256(body)
	canonical := method + "\n" + path + "\n" + ts + "\n" + hex.EncodeToString(sum[:])
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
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
		RoomID:   res.Room.ID,
		CallerFP: fingerprint(sess.PublicKey()),
		CallerIP: clientIP(sess.RemoteAddr()),
		Args:     args,
		Ticket:   ticket,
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
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(rigTimestampHdr, ts)
	req.Header.Set(rigSignatureHdr, signRigRequest(s.rigSecret, http.MethodPost, rigExecPath, ts, body))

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
