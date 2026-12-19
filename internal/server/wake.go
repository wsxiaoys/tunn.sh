package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

const (
	defaultWakeTimeout     = 20 * time.Second
	wakeHTTPRequestTimeout = 30 * time.Second
	wakeMaxErrorBody       = 4 << 10
	wakeMaxDiscardBody     = 64 << 10
)

var errWakeUnsupported = errors.New("wake unsupported by upstream")

// wakeError carries an error message from the wake path (either a bounded
// upstream error body or the wake timeout message) that must be forwarded
// verbatim without prepending an extra "tunn.sh: " prefix.
type wakeError struct {
	msg string
}

func (e *wakeError) Error() string { return e.msg }

func formatServerErr(err error) string {
	var we *wakeError
	if errors.As(err, &we) {
		return we.msg
	}
	return "tunn.sh: " + err.Error()
}

func (s *Server) wakeWaitTimeout() time.Duration {
	if s.wakeTimeout > 0 {
		return s.wakeTimeout
	}
	return defaultWakeTimeout
}

// wakeOffline resolves host for callerKey. When Mesh.Resolve fails with
// mesh.ErrOffline and the target node has a non-empty Upstream configured in
// s.execUpstreams, it wakes the node via a deduplicated signed POST /v1/exec
// ("touch", <node_name>) and waits for it to attach before re-resolving.
// All other errors (including authorization failures, unknown nodes, and nodes
// without a configured upstream) are returned unchanged.
func (s *Server) wakeOffline(ctx context.Context, callerKey, host string) (*mesh.Target, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	t, err := s.Mesh.Resolve(callerKey, host)
	if err == nil || !errors.Is(err, mesh.ErrOffline) {
		return t, err
	}
	offlineErr := err

	if len(s.execUpstreams) == 0 || s.execClient == nil {
		return nil, offlineErr
	}
	nodeName, err := mesh.ParseTarget(host)
	if err != nil {
		return nil, offlineErr
	}
	res, ok, err := s.Mesh.Store.Lookup(callerKey)
	if err != nil || !ok {
		return nil, offlineErr
	}
	nd, ok := res.Room.Node(nodeName)
	if !ok || nd.Upstream == "" {
		return nil, offlineErr
	}
	upstreamURL, ok := s.execUpstreams[nd.Upstream]
	if !ok {
		return nil, offlineErr
	}

	sfKey := res.Room.ID + "\x00" + nd.Name
	ch := s.wakeGroup.DoChan(sfKey, func() (any, error) {
		return nil, s.runWake(res.Room.ID, res.Room.Rev, nd.Key, nd.Name, nd.Upstream, upstreamURL)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			if errors.Is(r.Err, errWakeUnsupported) {
				return nil, offlineErr
			}
			return nil, r.Err
		}
	}
	return s.Mesh.Resolve(callerKey, host)
}

func (s *Server) runWake(roomID string, roomRev uint64, nodeKey, nodeName, upstreamKey string, upstreamURL *url.URL) error {
	baseCtx := s.lifecycleContext()
	if err := baseCtx.Err(); err != nil {
		return err
	}
	if s.isNodeOnline(roomID, nodeKey) {
		return nil
	}
	ticket, err := s.mintTicket(roomID, roomRev, "", execTicketTTL)
	if err != nil {
		slog.Warn("wake ticket mint failed", "upstream", upstreamKey, "room", roomID, "node", nodeName, "err", err)
		return &wakeError{msg: fmt.Sprintf("tunn.sh: failed to mint enrollment ticket for %s", nodeName)}
	}
	reqCtx, reqCancel := context.WithTimeout(baseCtx, wakeHTTPRequestTimeout)
	defer reqCancel()
	req, err := s.buildExecRequest(reqCtx, upstreamURL, execRequest{
		User:   upstreamKey,
		RoomID: roomID,
		Ticket: ticket,
		Args:   []string{"touch", nodeName},
	}, "")
	if err != nil {
		slog.Warn("wake request build failed", "upstream", upstreamKey, "room", roomID, "node", nodeName, "err", err)
		return &wakeError{msg: fmt.Sprintf("tunn.sh: %s service unavailable", upstreamKey)}
	}
	resp, err := s.execClient.Do(req)
	if err != nil {
		if baseCtx.Err() != nil {
			return baseCtx.Err()
		}
		slog.Warn("wake upstream request failed", "upstream", upstreamKey, "room", roomID, "node", nodeName, "err", err)
		return &wakeError{msg: fmt.Sprintf("tunn.sh: %s service unavailable", upstreamKey)}
	}
	defer resp.Body.Close()

	slog.Info("wake node", "upstream", upstreamKey, "room", roomID, "node", nodeName, "status", resp.StatusCode)

	switch resp.StatusCode {
	case http.StatusOK:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, wakeMaxDiscardBody))
		_ = resp.Body.Close()
		waitCtx, waitCancel := context.WithTimeout(baseCtx, s.wakeWaitTimeout())
		defer waitCancel()
		return s.waitForNodeAttach(waitCtx, roomID, nodeKey, nodeName)
	case http.StatusNotImplemented:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, wakeMaxDiscardBody))
		return errWakeUnsupported
	case http.StatusGone:
		msg := readWakeErrorBody(resp.Body, upstreamKey, resp.StatusCode)
		if err := s.Mesh.RemoveNode(roomID, nodeName); err != nil && !errors.Is(err, store.ErrNoMember) {
			slog.Warn("wake prune failed", "upstream", upstreamKey, "room", roomID, "node", nodeName, "err", err)
		}
		return &wakeError{msg: msg}
	default:
		return &wakeError{msg: readWakeErrorBody(resp.Body, upstreamKey, resp.StatusCode)}
	}
}

func (s *Server) isNodeOnline(roomID, nodeKey string) bool {
	for _, info := range s.Mesh.Online(roomID) {
		if info.Key == nodeKey {
			return true
		}
	}
	return false
}

func (s *Server) waitForNodeAttach(ctx context.Context, roomID, nodeKey, nodeName string) error {
	for {
		ch := s.Mesh.Watch()
		if s.isNodeOnline(roomID, nodeKey) {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &wakeError{msg: fmt.Sprintf("tunn.sh: %s did not wake in time", nodeName)}
			}
			return ctx.Err()
		}
	}
}

func readWakeErrorBody(r io.Reader, upstreamKey string, status int) string {
	raw, _ := io.ReadAll(io.LimitReader(r, wakeMaxErrorBody))
	msg := strings.TrimRightFunc(string(raw), unicode.IsSpace)
	if msg == "" {
		return fmt.Sprintf("tunn.sh: %s returned HTTP %d", upstreamKey, status)
	}
	return msg
}
