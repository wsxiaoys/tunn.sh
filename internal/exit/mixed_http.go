package exit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"tunn.sh/internal/naming"
)

func (s *MixedServer) handleHTTP(conn net.Conn, br *bufio.Reader) {
	bw := bufio.NewWriter(conn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if req.Method == http.MethodConnect {
			s.handleHTTPConnect(conn, br, bw, req)
			return
		}
		keepAlive := s.handleHTTPForward(conn, br, bw, req)
		if keepAlive {
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				_ = req.Body.Close()
				return
			}
		}
		_ = req.Body.Close()
		if !keepAlive {
			return
		}
	}
}

func (s *MixedServer) handleHTTPConnect(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, req *http.Request) {
	defer req.Body.Close()

	target := req.URL.Host
	if target == "" {
		target = req.Host
	}
	host, port, err := splitHostPortDefault(target, 443)
	if err != nil {
		writeHTTPError(bw, http.StatusBadRequest, "invalid CONNECT target", true)
		return
	}

	dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
	upstream, err := s.dialTarget(dialCtx, host, port)
	cancel()
	if err != nil {
		writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		return
	}
	defer upstream.Close()

	if _, err := bw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := bw.Flush(); err != nil {
		return
	}
	spliceConns(s.ctx, &bufferedConn{Conn: conn, br: br}, upstream)
}

func (s *MixedServer) handleHTTPForward(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, req *http.Request) (keepAlive bool) {
	target := req.URL.Host
	if target == "" {
		target = req.Host
	}
	defaultPort := uint16(80)
	if strings.EqualFold(req.URL.Scheme, "https") {
		defaultPort = 443
	}
	host, port, err := splitHostPortDefault(target, defaultPort)
	if err != nil {
		writeHTTPError(bw, http.StatusBadRequest, "invalid proxy request target", true)
		return false
	}

	reqKeepAlive := !req.Close && (req.ProtoAtLeast(1, 1) || strings.EqualFold(req.Header.Get("Connection"), "keep-alive"))

	if _, isTunn := naming.ParseTunnHost(host); isTunn {
		if s.cfg.TunnHTTPHandler != nil {
			tunnReq := req.WithContext(s.ctx)
			if tunnReq.Body != nil && tunnReq.Body != http.NoBody {
				tunnReq.Body = io.NopCloser(tunnReq.Body)
			}
			if tunnReq.URL.Host == "" {
				tunnReq.URL.Host = target
			}
			rw := &mixedHTTPResponseWriter{
				conn:      conn,
				br:        br,
				bw:        bw,
				header:    make(http.Header),
				closeConn: !reqKeepAlive,
				isHead:    req.Method == http.MethodHead,
				isHTTP10:  !req.ProtoAtLeast(1, 1),
			}
			s.cfg.TunnHTTPHandler.ServeHTTP(rw, tunnReq)
			if rw.hijacked {
				return false
			}
			rw.finish()
			return !rw.closeConn && rw.writeErr == nil
		}
		if s.cfg.DialTunn == nil {
			writeHTTPError(bw, http.StatusBadGateway, ErrTunnNotRouted.Error(), true)
			return false
		}
	} else if hasTunnSuffix(host) {
		writeHTTPError(bw, http.StatusBadGateway, fmt.Errorf("%w: invalid .tunn host %q", ErrAddrNotAllowed, host).Error(), true)
		return false
	}

	outReq := req.Clone(s.ctx)
	outReq.RequestURI = ""
	if outReq.Body != nil && outReq.Body != http.NoBody {
		outReq.Body = io.NopCloser(outReq.Body)
	}
	if outReq.URL.Scheme == "" {
		outReq.URL.Scheme = "http"
	}
	if outReq.Host == "" {
		outReq.Host = target
	}
	outReq.URL.Host = net.JoinHostPort(host, strconv.Itoa(int(port)))
	stripHopByHopHeaders(outReq.Header)

	resp, err := s.transport.RoundTrip(outReq)
	if err != nil {
		writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		return false
	}
	defer resp.Body.Close()

	stripHopByHopHeaders(resp.Header)

	canKeepAlive := reqKeepAlive && (resp.ContentLength >= 0 || len(resp.TransferEncoding) > 0)
	resp.Close = !canKeepAlive

	if err := resp.Write(bw); err != nil {
		return false
	}
	if err := bw.Flush(); err != nil {
		return false
	}
	return canKeepAlive
}

// mixedHTTPResponseWriter adapts a raw MixedServer HTTP connection for an
// http.Handler (specifically TunnHTTPHandler), supporting HTTP/1.1 framing
// (Content-Length or chunked), http.Flusher, and http.Hijacker for WebSocket
// upgrades.
type mixedHTTPResponseWriter struct {
	conn          net.Conn
	br            *bufio.Reader
	bw            *bufio.Writer
	header        http.Header
	status        int
	wroteHeader   bool
	hijacked      bool
	closeConn     bool
	isHead        bool
	isHTTP10      bool
	noBody        bool
	hasCL         bool
	contentLength int64
	written       int64
	chunked       bool
	writeErr      error
}

func (w *mixedHTTPResponseWriter) Header() http.Header {
	return w.header
}

func (w *mixedHTTPResponseWriter) WriteHeader(code int) {
	if w.hijacked || w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = code

	w.noBody = w.isHead || code == http.StatusNoContent || code == http.StatusNotModified || (code >= 100 && code < 200)
	if rawCL := strings.TrimSpace(w.header.Get("Content-Length")); rawCL != "" {
		if cl, err := strconv.ParseInt(rawCL, 10, 64); err == nil && cl >= 0 {
			w.hasCL = true
			w.contentLength = cl
		}
	}
	if !w.noBody && !w.hasCL {
		if w.isHTTP10 {
			w.closeConn = true
		} else {
			w.chunked = true
		}
	}

	statusText := http.StatusText(code)
	if statusText == "" {
		statusText = "status code " + strconv.Itoa(code)
	}
	if _, err := fmt.Fprintf(w.bw, "HTTP/1.1 %d %s\r\n", code, statusText); err != nil {
		w.writeErr = err
		return
	}
	exclude := map[string]bool{
		"Connection":        true,
		"Transfer-Encoding": true,
	}
	if err := w.header.WriteSubset(w.bw, exclude); err != nil {
		w.writeErr = err
		return
	}
	if w.chunked {
		if _, err := w.bw.WriteString("Transfer-Encoding: chunked\r\n"); err != nil {
			w.writeErr = err
			return
		}
	}
	if w.closeConn {
		if _, err := w.bw.WriteString("Connection: close\r\n"); err != nil {
			w.writeErr = err
			return
		}
	} else {
		if _, err := w.bw.WriteString("Connection: keep-alive\r\n"); err != nil {
			w.writeErr = err
			return
		}
	}
	if _, err := w.bw.WriteString("\r\n"); err != nil {
		w.writeErr = err
	}
}

func (w *mixedHTTPResponseWriter) Write(p []byte) (int, error) {
	if w.hijacked {
		return 0, http.ErrHijacked
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.noBody {
		return 0, http.ErrBodyNotAllowed
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	if w.chunked {
		if _, err := fmt.Fprintf(w.bw, "%x\r\n", len(p)); err != nil {
			w.writeErr = err
			return 0, err
		}
		n, err := w.bw.Write(p)
		w.written += int64(n)
		if err != nil {
			w.writeErr = err
			return n, err
		}
		if _, err := w.bw.WriteString("\r\n"); err != nil {
			w.writeErr = err
			return n, err
		}
		return n, nil
	}
	n, err := w.bw.Write(p)
	w.written += int64(n)
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

func (w *mixedHTTPResponseWriter) Flush() {
	if w.hijacked {
		return
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.writeErr == nil {
		if err := w.bw.Flush(); err != nil {
			w.writeErr = err
		}
	}
}

func (w *mixedHTTPResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.hijacked {
		return nil, nil, http.ErrHijacked
	}
	if w.wroteHeader {
		return nil, nil, errors.New("exit: cannot hijack after writing response header")
	}
	w.hijacked = true
	return w.conn, bufio.NewReadWriter(w.br, w.bw), nil
}

func (w *mixedHTTPResponseWriter) finish() {
	if w.hijacked {
		return
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.noBody && w.hasCL && w.written != w.contentLength {
		w.closeConn = true
	}
	if w.chunked && w.writeErr == nil {
		if _, err := w.bw.WriteString("0\r\n\r\n"); err != nil {
			w.writeErr = err
		}
	}
	if w.writeErr == nil {
		if err := w.bw.Flush(); err != nil {
			w.writeErr = err
		}
	}
}

func splitHostPortDefault(hostport string, defaultPort uint16) (string, uint16, error) {
	hp := strings.TrimSpace(hostport)
	if hp == "" {
		return "", 0, errors.New("empty host")
	}
	host, portStr, err := net.SplitHostPort(hp)
	if err != nil {
		// No port supplied; strip brackets for bare IPv6 literals.
		if strings.HasPrefix(hp, "[") && strings.HasSuffix(hp, "]") {
			hp = hp[1 : len(hp)-1]
		}
		if hp == "" || strings.ContainsAny(hp, " \t\r\n") {
			return "", 0, fmt.Errorf("invalid host %q", hostport)
		}
		return hp, defaultPort, nil
	}
	if host == "" {
		return "", 0, fmt.Errorf("empty host in %q", hostport)
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || p == 0 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, uint16(p), nil
}

func writeHTTPError(bw *bufio.Writer, status int, msg string, closeConn bool) {
	body := msg + "\n"
	connHdr := "keep-alive"
	if closeConn {
		connHdr = "close"
	}
	_, _ = fmt.Fprintf(bw,
		"HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: %s\r\n\r\n%s",
		status, http.StatusText(status), len(body), connHdr, body,
	)
	_ = bw.Flush()
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if f := strings.TrimSpace(field); f != "" {
				h.Del(f)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}
