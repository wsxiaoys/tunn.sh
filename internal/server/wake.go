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

// wakeIfOffline wakes the node named by host when it has a configured Upstream
// in s.execUpstreams and waits for it to attach, returning nil on success.
// baseline (when hasBaseline is true) is the stale registration/lease epoch the
// caller failed against; it is never sampled inside runWake. When waking is not
// configured for the node (or the upstream answers 501 Not Implemented),
// offlineErr is returned unchanged. Any other wake failure (timeout, 4xx/5xx
// body, or caller cancellation) is returned directly.
func (s *Server) wakeIfOffline(ctx context.Context, callerKey, host string, offlineErr error, baseline string, hasBaseline bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(s.execUpstreams) == 0 || s.execClient == nil {
		return offlineErr
	}
	nodeName, err := mesh.ParseTarget(host)
	if err != nil {
		return offlineErr
	}
	res, ok, err := s.Mesh.Store.Lookup(callerKey)
	if err != nil || !ok {
		return offlineErr
	}
	nd, ok := res.Room.Node(nodeName)
	if !ok {
		return offlineErr
	}
	upstreamKey, upstreamTarget := nd.UpstreamTarget()
	if upstreamKey == "" {
		return offlineErr
	}
	upstream, ok := s.execUpstreams[upstreamKey]
	if !ok || !upstream.hasCap(ExecCapTouch) {
		return offlineErr
	}

	sfKey := res.Room.ID + "\x00" + nd.Name
	ch := s.wakeGroup.DoChan(sfKey, func() (any, error) {
		return nil, s.runWake(res.Room.ID, res.Room.Rev, nd.Key, nd.Name, upstreamKey, upstreamTarget, upstream.URL, baseline, hasBaseline)
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			if errors.Is(r.Err, errWakeUnsupported) {
				return offlineErr
			}
			return r.Err
		}
	}
	return nil
}

// wakeOffline resolves host for callerKey. When Mesh.Resolve fails with
// mesh.ErrOffline and the target node has a non-empty Upstream configured in
// s.execUpstreams, it wakes the node via a deduplicated signed POST /v1/exec
// ("touch", <upstream_target>) and waits for it to attach before re-resolving.
// All other errors (including authorization failures, unknown nodes, and nodes
// without a configured upstream) are returned unchanged.
func (s *Server) wakeOffline(ctx context.Context, callerKey, host string) (*mesh.Target, error) {
	t, err := s.Mesh.Resolve(callerKey, host)
	if err == nil || !errors.Is(err, mesh.ErrOffline) {
		return t, err
	}
	if err := s.wakeIfOffline(ctx, callerKey, host, err, "", false); err != nil {
		return nil, err
	}
	return s.Mesh.Resolve(callerKey, host)
}

func (s *Server) runWake(roomID string, roomRev uint64, nodeKey, nodeName, upstreamKey, upstreamTarget string, upstreamURL *url.URL, baseline string, hasBaseline bool) error {
	baseCtx := s.lifecycleContext()
	if err := baseCtx.Err(); err != nil {
		return err
	}
	// baseline is the stale registration/lease epoch the caller failed against
	// (never sampled inside runWake): an already-reattached node returns
	// promptly, while the known stale epoch still triggers a wake and wait.
	if s.nodeAttachedSince(roomID, nodeKey, baseline, hasBaseline) {
		return nil
	}
	ticket, err := s.mintTicket(roomID, roomRev, "", execTicketTTL)
	if err != nil {
		slog.Warn("wake ticket mint failed", "upstream", upstreamKey, "room", roomID, "node", nodeName, "err", err)
		return &wakeError{msg: fmt.Sprintf("tunn.sh: failed to mint enrollment ticket for %s", nodeName)}
	}
	reqCtx, reqCancel := context.WithTimeout(baseCtx, wakeHTTPRequestTimeout)
	defer reqCancel()
	req, err := s.buildExecRequest(reqCtx, upstreamURL, execPath, execRequest{
		User:   upstreamKey,
		RoomID: roomID,
		Ticket: ticket,
		Args:   []string{"touch", upstreamTarget},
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
		return s.waitForNodeAttach(waitCtx, roomID, nodeKey, nodeName, baseline, hasBaseline)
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

func (s *Server) nodeAttachedSince(roomID, nodeKey, baseline string, hasBaseline bool) bool {
	if s.Mesh.HoldsNode(roomID, nodeKey) {
		return true
	}
	if !hasBaseline {
		// No stale registration was observed (e.g. Resolve found no lease);
		// any attachable target now is a fresh attach.
		return s.Mesh.NodeAttachable(roomID, nodeKey)
	}
	reg, ok := s.Mesh.NodeRegistration(roomID, nodeKey)
	return ok && reg != baseline
}

func (s *Server) waitForNodeAttach(ctx context.Context, roomID, nodeKey, nodeName, baseline string, hasBaseline bool) error {
	w := s.Mesh.WatchNode(nodeKey)
	defer w.Close()
	for {
		if s.nodeAttachedSince(roomID, nodeKey, baseline, hasBaseline) {
			return nil
		}
		select {
		case <-w.C():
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
