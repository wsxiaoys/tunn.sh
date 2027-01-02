package ext

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	defaultInitialBackoff = 200 * time.Millisecond
	defaultMaxBackoff     = 5 * time.Second
	maxShellBodyBytes     = 64 * 1024
	maxEventBodyBytes     = 16 * 1024
)

// ShellHandler handles an incoming POST /_shell request from the host.
// To accept the shell session, call accept() to perform the 101 upgrade and
// obtain the bidirectional *ShellStream. Returning without calling accept()
// declines the shell with 204 No Content so the host falls back to its bare PTY.
type ShellHandler func(ctx context.Context, req ShellRequest, accept func() (*ShellStream, error))

// EventHandler handles an incoming POST /_events notification from the host.
type EventHandler func(ctx context.Context, ev Event)

// ClientConfig configures an extension Client.
type ClientConfig struct {
	Name           string
	Meta           json.RawMessage
	SocketPath     string
	Transport      string // TransportYamux (default) or TransportHTTP
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	OnConnected    func()
	OnDisconnected func(error)
}

// Client connects an extension to the tunn daemon Unix socket, registers via
// POST /v1/ext, serves proxied HTTP / internal host hooks, and calls core
// presence/push uplink endpoints.
type Client struct {
	cfg        ClientConfig
	sockPath   string
	transport  string
	httpClient *http.Client

	mu           sync.RWMutex
	httpHandler  http.Handler
	shellHandler ShellHandler
	eventHandler EventHandler
}

// NewClient constructs a Client for an extension.
func NewClient(cfg ClientConfig) *Client {
	sock := strings.TrimSpace(cfg.SocketPath)
	if sock == "" {
		sock = DefaultSocketPath()
	}
	tr := strings.TrimSpace(cfg.Transport)
	if tr == "" {
		tr = TransportYamux
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.MaxBackoff < cfg.InitialBackoff {
		cfg.MaxBackoff = cfg.InitialBackoff
	}

	unixTransport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		DisableCompression: true,
	}

	return &Client{
		cfg:       cfg,
		sockPath:  sock,
		transport: tr,
		httpClient: &http.Client{
			Transport: unixTransport,
			Timeout:   15 * time.Second,
		},
	}
}

// HandleHTTP sets the http.Handler serving requests proxied from /ext/<name>/*.
func (c *Client) HandleHTTP(h http.Handler) {
	c.mu.Lock()
	c.httpHandler = h
	c.mu.Unlock()
}

// OnShell sets the ShellHandler invoked for internal POST /_shell requests.
func (c *Client) OnShell(fn ShellHandler) {
	c.mu.Lock()
	c.shellHandler = fn
	c.mu.Unlock()
}

// OnEvent sets the EventHandler invoked for internal POST /_events requests.
func (c *Client) OnEvent(fn EventHandler) {
	c.mu.Lock()
	c.eventHandler = fn
	c.mu.Unlock()
}

// Run connects and serves until ctx is cancelled, reconnecting with exponential
// backoff whenever the daemon socket disconnects or restarts.
func (c *Client) Run(ctx context.Context) error {
	if !ValidName(c.cfg.Name) {
		return fmt.Errorf("ext: invalid extension name %q", c.cfg.Name)
	}
	backoff := c.cfg.InitialBackoff
	for {
		start := time.Now()
		err := c.ConnectOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.cfg.OnDisconnected != nil {
			c.cfg.OnDisconnected(err)
		}
		if time.Since(start) >= time.Second {
			backoff = c.cfg.InitialBackoff
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, c.cfg.MaxBackoff)
	}
}

// ConnectOnce dials daemon.sock, registers once, and blocks until the session
// closes or ctx is cancelled.
func (c *Client) ConnectOnce(ctx context.Context) error {
	if !ValidName(c.cfg.Name) {
		return fmt.Errorf("ext: invalid extension name %q", c.cfg.Name)
	}
	meta, err := ValidateMeta(c.cfg.Meta)
	if err != nil {
		return err
	}
	if c.transport == TransportHTTP {
		return c.connectOnceHTTP(ctx, meta)
	}
	return c.connectOnceYamux(ctx, meta)
}

func (c *Client) connectOnceYamux(ctx context.Context, meta json.RawMessage) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.sockPath)
	if err != nil {
		return err
	}

	stopDialCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})

	body, err := json.Marshal(RegisterRequest{
		Name:     c.cfg.Name,
		Protocol: ProtocolVersion,
		Meta:     meta,
	})
	if err != nil {
		stopDialCancel()
		_ = conn.Close()
		return err
	}

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "POST /v1/ext HTTP/1.1\r\nHost: daemon\r\nConnection: Upgrade\r\nUpgrade: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		TransportYamux, len(body))
	reqBuf.Write(body)

	if _, err := conn.Write(reqBuf.Bytes()); err != nil {
		stopDialCancel()
		_ = conn.Close()
		return err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		stopDialCancel()
		_ = conn.Close()
		return err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		stopDialCancel()
		_ = conn.Close()
		return parseStatusError(resp.StatusCode, errBody)
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), TransportYamux) {
		_ = resp.Body.Close()
		stopDialCancel()
		_ = conn.Close()
		return errors.New("ext: 101 response missing Upgrade: yamux")
	}

	var rwc io.ReadWriteCloser = conn
	if br.Buffered() > 0 {
		buffered := int64(br.Buffered())
		rwc = &bufferedConn{
			Conn: conn,
			r:    io.MultiReader(io.LimitReader(br, buffered), conn),
		}
	}

	sess, err := yamux.Server(rwc, newYamuxConfig())
	if err != nil {
		stopDialCancel()
		_ = conn.Close()
		return err
	}

	srv := &http.Server{
		Handler:           c.internalHandler(),
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	stopCancel := context.AfterFunc(ctx, func() {
		_ = sess.Close()
		_ = srv.Close()
	})
	stopDialCancel()
	defer func() {
		stopCancel()
		_ = sess.Close()
		_ = srv.Close()
	}()

	if c.cfg.OnConnected != nil {
		c.cfg.OnConnected()
	}

	err = srv.Serve(sess)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *Client) connectOnceHTTP(ctx context.Context, meta json.RawMessage) error {
	body, err := json.Marshal(RegisterRequest{
		Name:     c.cfg.Name,
		Protocol: ProtocolVersion,
		Meta:     meta,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/v1/ext", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// Dedicated client without Timeout so the SSE stream can stay open indefinitely.
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "unix", c.sockPath)
		},
		DisableCompression: true,
	}
	defer tr.CloseIdleConnections()

	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return parseStatusError(resp.StatusCode, errBody)
	}
	if c.cfg.OnConnected != nil {
		c.cfg.OnConnected()
	}
	_, err = io.Copy(io.Discard, resp.Body)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *Client) internalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_shell":
			c.handleShellRequest(w, r)
			return
		case "/_events":
			c.handleEventRequest(w, r)
			return
		}
		c.mu.RLock()
		h := c.httpHandler
		c.mu.RUnlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (c *Client) handleShellRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	c.mu.RLock()
	fn := c.shellHandler
	c.mu.RUnlock()
	if fn == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxShellBodyBytes+1))
	if err != nil || len(body) > maxShellBodyBytes {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req ShellRequest
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	accepted := false
	accept := func() (*ShellStream, error) {
		if accepted {
			return nil, errors.New("ext: accept already called")
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			return nil, errors.New("ext: connection hijacking unavailable")
		}
		conn, bufrw, err := hj.Hijack()
		if err != nil {
			return nil, err
		}
		accepted = true
		_ = conn.SetDeadline(time.Time{})
		if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", ShellUpgrade); err != nil {
			_ = conn.Close()
			return nil, err
		}
		var br *bufio.Reader
		if bufrw != nil {
			br = bufrw.Reader
		}
		return NewShellStream(conn, br), nil
	}

	fn(r.Context(), req, accept)
	if !accepted {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (c *Client) handleEventRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEventBodyBytes+1))
	if err != nil || len(body) > maxEventBodyBytes {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var ev Event
	if err := json.Unmarshal(body, &ev); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	c.mu.RLock()
	fn := c.eventHandler
	c.mu.RUnlock()
	if fn != nil {
		fn(r.Context(), ev)
	}
	w.WriteHeader(http.StatusNoContent)
}

// PutPresence publishes an opaque presence payload and optional counters to
// PUT /v1/presence/{key} on daemon.sock. Returns *BudgetError on 413.
func (c *Client) PutPresence(ctx context.Context, key string, req PresenceUpdateRequest) error {
	if req.Ext == "" {
		req.Ext = c.cfg.Name
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://daemon/v1/presence/"+url.PathEscape(key), bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return parseUplinkError(resp.StatusCode, errBody)
}

// SendPush sends an opaque one-shot push payload to POST /v1/push on daemon.sock.
// Returns *BudgetError on 413 or *StatusError on 409/503/other errors.
func (c *Client) SendPush(ctx context.Context, req PushRequest) (PushResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return PushResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/v1/push", bytes.NewReader(body))
	if err != nil {
		return PushResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return PushResponse{}, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var out PushResponse
		if len(bytes.TrimSpace(respBody)) > 0 {
			if err := json.Unmarshal(respBody, &out); err != nil {
				return PushResponse{}, err
			}
		}
		return out, nil
	}
	return PushResponse{}, parseUplinkError(resp.StatusCode, respBody)
}

// DismissPush sends DELETE /v1/push/{id}?room_id=... to daemon.sock.
func (c *Client) DismissPush(ctx context.Context, id, roomID string) error {
	u := "http://daemon/v1/push/" + url.PathEscape(id)
	if roomID != "" {
		u += "?room_id=" + url.QueryEscape(roomID)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return parseUplinkError(resp.StatusCode, errBody)
}

func parseUplinkError(status int, body []byte) error {
	if status == http.StatusRequestEntityTooLarge {
		var payload struct {
			Error           string `json:"error"`
			MaxPayloadBytes int    `json:"max_payload_bytes"`
		}
		_ = json.Unmarshal(body, &payload)
		return &BudgetError{
			MaxPayloadBytes: payload.MaxPayloadBytes,
			Message:         payload.Error,
		}
	}
	return parseStatusError(status, body)
}

func parseStatusError(status int, body []byte) error {
	var payload struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(body, &payload)
	msg := payload.Error
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return &StatusError{
		StatusCode: status,
		Message:    msg,
		Code:       payload.Code,
	}
}
