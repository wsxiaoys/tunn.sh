package ext

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	defaultSSEKeepalive     = 15 * time.Second
	defaultShellDialTimeout = 2 * time.Second
	defaultEventTimeout     = 2 * time.Second
)

// HostOptions configures an extension Host. Zero values use safe defaults.
type HostOptions struct {
	// OnConnect is invoked after an extension registers (outside host locks).
	OnConnect func(name string, entry StatusEntry)
	// OnDisconnect is invoked when a registered extension disconnects without
	// having been replaced by a newer connection and while the host is not closing.
	OnDisconnect func(name string)
	// SSEKeepalive sets the keepalive comment interval for held HTTP/SSE
	// registrations. Zero uses 15s.
	SSEKeepalive time.Duration
	// ShellDialTimeout bounds the POST /_shell upgrade handshake. Zero uses 2s.
	ShellDialTimeout time.Duration
	// EventTimeout bounds fire-and-forget POST /_events calls. Zero uses 2s.
	EventTimeout time.Duration
}

type extEntry struct {
	gen       uint64
	name      string
	transport string
	meta      json.RawMessage

	// yamux mode
	sess          *yamux.Session
	transportHTTP *http.Transport
	proxy         *httputil.ReverseProxy

	// held HTTP/SSE mode
	closeCh chan struct{}
	exited  chan struct{}

	closeOnce sync.Once
}

func (e *extEntry) close() {
	e.closeOnce.Do(func() {
		if e.sess != nil {
			_ = e.sess.Close()
		}
		if e.transportHTTP != nil {
			e.transportHTTP.CloseIdleConnections()
		}
		if e.closeCh != nil {
			close(e.closeCh)
		}
	})
}

func (e *extEntry) statusEntry() StatusEntry {
	se := StatusEntry{Transport: e.transport}
	if len(e.meta) > 0 {
		se.Meta = append(json.RawMessage(nil), e.meta...)
	}
	return se
}

// Host manages registered extensions over daemon.sock, serving POST /v1/ext,
// /ext/<name>/* reverse proxying, and internal yamux hooks (/_shell, /_events).
type Host struct {
	opts HostOptions

	mu      sync.RWMutex
	closed  bool
	nextGen uint64
	exts    map[string]*extEntry
}

// NewHost creates a new extension Host.
func NewHost(opts HostOptions) *Host {
	if opts.SSEKeepalive <= 0 {
		opts.SSEKeepalive = defaultSSEKeepalive
	}
	if opts.ShellDialTimeout <= 0 {
		opts.ShellDialTimeout = defaultShellDialTimeout
	}
	if opts.EventTimeout <= 0 {
		opts.EventTimeout = defaultEventTimeout
	}
	return &Host{
		opts: opts,
		exts: make(map[string]*extEntry),
	}
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func newYamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	return cfg
}

// HandleRegister serves POST /v1/ext for both Upgrade: yamux and plain held
// HTTP/SSE extension registrations.
func (h *Host) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed", "")
		return
	}

	h.mu.RLock()
	closed := h.closed
	h.mu.RUnlock()
	if closed {
		writeJSONError(w, http.StatusServiceUnavailable, "extension host is shutting down", "")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRegisterBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body", "")
		return
	}
	if len(body) > MaxRegisterBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("registration body exceeds %d bytes", MaxRegisterBodyBytes), "")
		return
	}

	var req RegisterRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON registration body", "")
		return
	}
	if !ValidName(req.Name) {
		writeJSONError(w, http.StatusBadRequest, "invalid extension name", "")
		return
	}
	if req.Protocol != ProtocolVersion {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported protocol version %d (want %d)", req.Protocol, ProtocolVersion), "")
		return
	}
	meta, err := ValidateMeta(req.Meta)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error(), "")
		return
	}

	upgrade := strings.TrimSpace(r.Header.Get("Upgrade"))
	if upgrade != "" {
		if !strings.EqualFold(upgrade, TransportYamux) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported upgrade %q", upgrade), "")
			return
		}
		h.handleRegisterYamux(w, req.Name, meta)
		return
	}
	h.handleRegisterHTTP(w, r, req.Name, meta)
}

func (h *Host) handleRegisterYamux(w http.ResponseWriter, name string, meta json.RawMessage) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "connection hijacking unavailable", "")
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})

	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: yamux\r\n\r\n"); err != nil {
		_ = conn.Close()
		return
	}

	var rwc io.ReadWriteCloser = conn
	if bufrw != nil && bufrw.Reader != nil && bufrw.Reader.Buffered() > 0 {
		buffered := int64(bufrw.Reader.Buffered())
		rwc = &bufferedConn{
			Conn: conn,
			r:    io.MultiReader(io.LimitReader(bufrw.Reader, buffered), conn),
		}
	}

	sess, err := yamux.Client(rwc, newYamuxConfig())
	if err != nil {
		_ = conn.Close()
		return
	}

	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return sess.OpenStream()
		},
		DisableCompression: true,
		MaxIdleConns:       16,
		IdleConnTimeout:    90 * time.Second,
	}
	proxy := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(pr *httputil.ProxyRequest) {
			subPath := stripExtPrefix(pr.In.URL.Path, name)
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "ext." + name
			pr.Out.URL.Path = subPath
			if pr.In.URL.RawPath != "" {
				pr.Out.URL.RawPath = stripExtPrefix(pr.In.URL.RawPath, name)
			} else {
				pr.Out.URL.RawPath = ""
			}
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() != nil {
				return
			}
			if sess.IsClosed() {
				writeExtUnavailable(rw, name)
				return
			}
			writeJSONError(rw, http.StatusBadGateway, fmt.Sprintf("extension %q upstream error", name), "")
		},
	}

	entry := &extEntry{
		name:          name,
		transport:     TransportYamux,
		meta:          meta,
		sess:          sess,
		transportHTTP: tr,
		proxy:         proxy,
	}

	replaced, ok := h.registerEntry(entry)
	if !ok {
		entry.close()
		return
	}
	if replaced != nil {
		replaced.close()
	}
	if h.opts.OnConnect != nil {
		h.opts.OnConnect(name, entry.statusEntry())
	}

	go func() {
		<-sess.CloseChan()
		tr.CloseIdleConnections()
		h.deregisterEntry(entry)
	}()
}

func (h *Host) handleRegisterHTTP(w http.ResponseWriter, r *http.Request, name string, meta json.RawMessage) {
	entry := &extEntry{
		name:      name,
		transport: TransportHTTP,
		meta:      meta,
		closeCh:   make(chan struct{}),
		exited:    make(chan struct{}),
	}

	replaced, ok := h.registerEntry(entry)
	if !ok {
		close(entry.exited)
		writeJSONError(w, http.StatusServiceUnavailable, "extension host is shutting down", "")
		return
	}
	defer func() {
		h.deregisterEntry(entry)
		close(entry.exited)
	}()
	if replaced != nil {
		replaced.close()
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	if h.opts.OnConnect != nil {
		h.opts.OnConnect(name, entry.statusEntry())
	}

	ticker := time.NewTicker(h.opts.SSEKeepalive)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-entry.closeCh:
			return
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

func (h *Host) registerEntry(entry *extEntry) (replaced *extEntry, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false
	}
	h.nextGen++
	entry.gen = h.nextGen
	replaced = h.exts[entry.name]
	h.exts[entry.name] = entry
	return replaced, true
}

func (h *Host) deregisterEntry(entry *extEntry) {
	h.mu.Lock()
	removed := false
	if cur, ok := h.exts[entry.name]; ok && cur == entry {
		delete(h.exts, entry.name)
		removed = true
	}
	onDisconnect := h.opts.OnDisconnect
	closed := h.closed
	h.mu.Unlock()

	if removed && !closed && onDisconnect != nil {
		onDisconnect(entry.name)
	}
}

// ServeExt serves /ext/<name>/* requests by hard-blocking /ext/<name>/_* with
// 404, returning 503 ext_unavailable for unregistered or non-yamux extensions,
// and reverse-proxying the stripped path over the extension's yamux session.
func (h *Host) ServeExt(w http.ResponseWriter, r *http.Request) {
	name, subPath, ok := parseExtRoute(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if isInternalExtSubPath(subPath) {
		http.NotFound(w, r)
		return
	}
	if r.URL.RawPath != "" {
		if _, rawSub, rawOK := parseExtRoute(r.URL.RawPath); !rawOK || isInternalExtSubPath(rawSub) {
			http.NotFound(w, r)
			return
		}
	}

	h.mu.RLock()
	entry := h.exts[name]
	h.mu.RUnlock()

	if entry == nil || entry.sess == nil || entry.sess.IsClosed() || entry.proxy == nil {
		writeExtUnavailable(w, name)
		return
	}
	entry.proxy.ServeHTTP(w, r)
}

func parseExtRoute(p string) (name, subPath string, ok bool) {
	if !strings.HasPrefix(p, "/ext/") {
		return "", "", false
	}
	rest := strings.TrimPrefix(p, "/ext/")
	name, tail, hasSlash := strings.Cut(rest, "/")
	if !ValidName(name) {
		return "", "", false
	}
	if !hasSlash || tail == "" {
		return name, "/", true
	}
	return name, "/" + tail, true
}

func stripExtPrefix(p, name string) string {
	prefix := "/ext/" + name
	sub := strings.TrimPrefix(p, prefix)
	if sub == "" {
		return "/"
	}
	if !strings.HasPrefix(sub, "/") {
		return "/" + sub
	}
	return sub
}

func isInternalExtSubPath(subPath string) bool {
	if strings.HasPrefix(subPath, "/_") {
		return true
	}
	if strings.HasPrefix(strings.TrimLeft(subPath, "/"), "_") {
		return true
	}
	cleaned := path.Clean("/" + subPath)
	return strings.HasPrefix(cleaned, "/_")
}

// Status returns a snapshot of all currently registered extensions for GET /v1/status.
// Returns nil when no extensions are registered (so omitempty omits the field).
func (h *Host) Status() map[string]StatusEntry {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.exts) == 0 {
		return nil
	}
	out := make(map[string]StatusEntry, len(h.exts))
	for name, entry := range h.exts {
		if entry.sess != nil && entry.sess.IsClosed() {
			continue
		}
		out[name] = entry.statusEntry()
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// HasYamux reports whether name is currently registered with an open yamux session.
func (h *Host) HasYamux(name string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	entry := h.exts[name]
	h.mu.RUnlock()
	return entry != nil && entry.sess != nil && !entry.sess.IsClosed()
}

// OpenShell sends POST /_shell (Upgrade: tunn-shell) over name's yamux session.
// Returns (nil, false, nil) if name is unavailable or declines with 204 No Content.
// Returns (stream, true, nil) on 101 Switching Protocols.
func (h *Host) OpenShell(ctx context.Context, name string, req ShellRequest) (*ShellStream, bool, error) {
	if h == nil {
		return nil, false, nil
	}
	h.mu.RLock()
	entry := h.exts[name]
	h.mu.RUnlock()
	if entry == nil || entry.sess == nil || entry.sess.IsClosed() {
		return nil, false, nil
	}

	hsCtx, hsCancel := context.WithTimeout(ctx, h.opts.ShellDialTimeout)
	defer hsCancel()

	body, err := json.Marshal(req)
	if err != nil {
		return nil, false, err
	}

	stream, err := entry.sess.OpenStream()
	if err != nil {
		return nil, false, err
	}

	stopCancel := context.AfterFunc(hsCtx, func() {
		_ = stream.Close()
	})

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "POST /_shell HTTP/1.1\r\nHost: ext.%s\r\nConnection: Upgrade\r\nUpgrade: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		name, ShellUpgrade, len(body))
	reqBuf.Write(body)

	if _, err := stream.Write(reqBuf.Bytes()); err != nil {
		stopCancel()
		_ = stream.Close()
		if hsCtx.Err() != nil {
			return nil, false, hsCtx.Err()
		}
		return nil, false, err
	}

	br := bufio.NewReader(stream)
	dummyReq := &http.Request{Method: http.MethodPost}
	resp, err := http.ReadResponse(br, dummyReq)
	if !stopCancel() {
		_ = stream.Close()
		return nil, false, hsCtx.Err()
	}
	if err != nil {
		_ = stream.Close()
		return nil, false, err
	}

	switch resp.StatusCode {
	case http.StatusNoContent:
		_ = resp.Body.Close()
		_ = stream.Close()
		return nil, false, nil
	case http.StatusSwitchingProtocols:
		if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), ShellUpgrade) {
			_ = resp.Body.Close()
			_ = stream.Close()
			return nil, false, fmt.Errorf("ext: /_shell 101 missing Upgrade: %s", ShellUpgrade)
		}
		return NewShellStream(stream, br), true, nil
	default:
		_ = resp.Body.Close()
		_ = stream.Close()
		return nil, false, fmt.Errorf("ext: /_shell unexpected status %d", resp.StatusCode)
	}
}

// SendEvent delivers a fire-and-forget JSON Event to name via POST /_events.
func (h *Host) SendEvent(ctx context.Context, name string, ev Event) error {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	entry := h.exts[name]
	h.mu.RUnlock()
	if entry == nil || entry.sess == nil || entry.sess.IsClosed() {
		return nil
	}

	evCtx, cancel := context.WithTimeout(ctx, h.opts.EventTimeout)
	defer cancel()

	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(evCtx, http.MethodPost, "http://ext."+name+"/_events", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := entry.transportHTTP.RoundTrip(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return nil
}

// BroadcastEvent delivers ev to every currently registered yamux extension.
func (h *Host) BroadcastEvent(ctx context.Context, ev Event) {
	if h == nil {
		return
	}
	h.mu.RLock()
	names := make([]string, 0, len(h.exts))
	for name, entry := range h.exts {
		if entry.sess != nil && !entry.sess.IsClosed() {
			names = append(names, name)
		}
	}
	h.mu.RUnlock()
	for _, name := range names {
		_ = h.SendEvent(ctx, name, ev)
	}
}

// Close immediately closes all hijacked yamux sessions and all held HTTP/SSE
// registrations. Must be called BEFORE http.Server.Shutdown so held HTTP/SSE
// connections release immediately instead of stalling shutdown.
func (h *Host) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	h.closed = true
	entries := make([]*extEntry, 0, len(h.exts))
	for _, entry := range h.exts {
		entries = append(entries, entry)
	}
	clear(h.exts)
	h.mu.Unlock()

	for _, entry := range entries {
		entry.close()
	}
	// Wait briefly for held HTTP/SSE handlers to observe closeCh and return.
	deadline := time.NewTimer(500 * time.Millisecond)
	defer deadline.Stop()
	for _, entry := range entries {
		if entry.exited == nil {
			continue
		}
		select {
		case <-entry.exited:
		case <-deadline.C:
			return nil
		}
	}
	return nil
}

func writeExtUnavailable(w http.ResponseWriter, name string) {
	writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("extension %q unavailable", name), CodeExtUnavailable)
}

func writeJSONError(w http.ResponseWriter, status int, msg, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := struct {
		Error string `json:"error"`
		Code  string `json:"code,omitempty"`
	}{
		Error: msg,
		Code:  code,
	}
	_ = json.NewEncoder(w).Encode(resp)
}
