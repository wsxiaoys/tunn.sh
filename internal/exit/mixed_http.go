package exit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

func (s *MixedServer) handleHTTP(conn net.Conn, br *bufio.Reader) {
	bw := bufio.NewWriter(conn)
	first := true
	for {
		if first {
			_ = conn.SetReadDeadline(time.Now().Add(mixedHandshakeTimeout))
		}
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if first {
			_ = conn.SetReadDeadline(time.Time{})
			first = false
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
	s.spliceTunnel(conn, br, upstream, host, port)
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

	node, isTunn := naming.ParseTunnHost(host)
	if !isTunn && hasTunnSuffix(host) {
		writeHTTPError(bw, http.StatusBadGateway, fmt.Errorf("%w: invalid .tunn host %q", ErrAddrNotAllowed, host).Error(), true)
		return false
	}
	if isTunn && s.cfg.DialTunn == nil {
		writeHTTPError(bw, http.StatusBadGateway, ErrTunnNotRouted.Error(), true)
		return false
	}

	if httprewrite.IsUpgrade(req.Header) {
		s.handleHTTPUpgrade(conn, br, bw, req, host, node, isTunn, port, target)
		return false
	}

	if isTunn {
		return s.handleHTTPTunn(bw, req, node, port, target, reqKeepAlive)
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
	return writeForwardedHTTPResponse(bw, req, resp, reqKeepAlive)
}

func (s *MixedServer) handleHTTPTunn(bw *bufio.Writer, req *http.Request, node string, port uint16, target string, reqKeepAlive bool) (keepAlive bool) {
	dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
	upstream, err := s.cfg.DialTunn(dialCtx, node, port)
	cancel()
	if err != nil {
		s.writeTunnHTTPError(bw, node, port, err)
		return false
	}
	defer upstream.Close()
	stop := context.AfterFunc(s.ctx, func() { _ = upstream.Close() })
	defer stop()

	origHost := node + naming.TargetSuffix
	portStr := strconv.Itoa(int(port))
	originKey := origHost + ":" + portStr
	rewrite := s.shouldRewriteTunn(origHost, port)

	outReq := req.Clone(s.ctx)
	outReq.RequestURI = ""
	outReq.URL.Scheme = ""
	outReq.URL.Host = ""
	if outReq.Body != nil && outReq.Body != http.NoBody {
		outReq.Body = io.NopCloser(outReq.Body)
	}
	if outReq.Host == "" {
		outReq.Host = target
	}
	outReq.Header = req.Header.Clone()
	stripHopByHopHeaders(outReq.Header)
	outReq.Close = true
	if rewrite {
		httprewrite.RewriteRequestHeaders(outReq, origHost, portStr)
	}

	if err := outReq.Write(upstream); err != nil {
		s.writeTunnHTTPError(bw, node, port, err)
		return false
	}
	rbr := bufio.NewReader(upstream)
	resp, err := httprewrite.ReadFinalResponse(rbr, outReq, bw)
	if err != nil {
		s.writeTunnHTTPError(bw, node, port, err)
		return false
	}
	defer resp.Body.Close()

	if s.cfg.OnTunnHTTPResponse != nil {
		s.cfg.OnTunnHTTPResponse(originKey, resp.StatusCode)
	}
	if rewrite {
		httprewrite.RewriteResponseHeaders(resp, origHost, portStr)
	}
	stripHopByHopHeaders(resp.Header)
	if rewrite {
		resp.Header.Set("X-Tunn-Rewrite-Host", httprewrite.LocalhostHeader(portStr))
	} else if s.cfg.OnTunnHostRejected != nil {
		if hr, matched := httprewrite.SniffHostRejection(req, resp, origHost, portStr); matched {
			if promptURL := s.cfg.OnTunnHostRejected(hr); promptURL != "" {
				resp.Header.Set("Refresh", "3; url="+promptURL)
				resp.Header.Set("Cache-Control", "no-store")
			}
		}
	}

	return writeForwardedHTTPResponse(bw, req, resp, reqKeepAlive)
}

func (s *MixedServer) handleHTTPUpgrade(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, req *http.Request, host, node string, isTunn bool, port uint16, target string) {
	dialCtx, cancel := context.WithTimeout(s.ctx, mixedHandshakeTimeout)
	upstream, err := s.dialTarget(dialCtx, host, port)
	cancel()
	if err != nil {
		if isTunn {
			s.writeTunnHTTPError(bw, node, port, err)
		} else {
			writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		}
		return
	}
	defer upstream.Close()
	stop := context.AfterFunc(s.ctx, func() {
		_ = conn.Close()
		_ = upstream.Close()
	})
	defer stop()

	var (
		origHost string
		portStr  string
		rewrite  bool
		entry    *tunnTunnelEntry
	)
	if isTunn {
		origHost = node + naming.TargetSuffix
		portStr = strconv.Itoa(int(port))
		var stale bool
		entry, rewrite, stale = s.registerTunnTunnel(origHost, port, conn, upstream)
		if stale {
			return
		}
		defer s.unregisterTunnTunnel(entry)
	}

	outReq := req.Clone(s.ctx)
	outReq.RequestURI = ""
	outReq.URL.Scheme = ""
	outReq.URL.Host = ""
	if outReq.Host == "" {
		outReq.Host = target
	}
	outReq.Header = req.Header.Clone()
	outReq.Header.Del("Proxy-Authorization")
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Del("Proxy-Authenticate")
	outReq.Header.Del("Keep-Alive")
	if rewrite {
		httprewrite.RewriteRequestHeaders(outReq, origHost, portStr)
	}

	if err := outReq.Write(upstream); err != nil {
		if isTunn {
			s.writeTunnHTTPError(bw, node, port, err)
		} else {
			writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		}
		return
	}
	rbr := bufio.NewReader(upstream)
	resp, err := httprewrite.ReadFinalResponse(rbr, outReq, bw)
	if err != nil {
		if isTunn {
			s.writeTunnHTTPError(bw, node, port, err)
		} else {
			writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
		}
		return
	}
	if rewrite {
		httprewrite.RewriteResponseHeaders(resp, origHost, portStr)
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		writeErr := resp.Write(bw)
		_ = resp.Body.Close()
		if writeErr != nil {
			return
		}
		if err := bw.Flush(); err != nil {
			return
		}
		httprewrite.Splice(&httprewrite.BufConn{Conn: conn, R: br}, nil, &httprewrite.BufRWC{ReadWriteCloser: upstream, R: rbr}, mixedHalfCloseGrace)
		return
	}

	defer resp.Body.Close()
	resp.Close = true
	_ = resp.Write(bw)
	_ = bw.Flush()
}

func (s *MixedServer) writeTunnHTTPError(bw *bufio.Writer, node string, port uint16, err error) {
	if s.cfg.FormatTunnHTTPError != nil {
		status, contentType, body := s.cfg.FormatTunnHTTPError(node, port, err)
		if status <= 0 {
			status = http.StatusBadGateway
		}
		if contentType == "" {
			contentType = "text/plain; charset=utf-8"
		}
		_, _ = fmt.Fprintf(bw,
			"HTTP/1.1 %d %s\r\nContent-Type: %s\r\nCache-Control: no-store\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			status, http.StatusText(status), contentType, len(body), body,
		)
		_ = bw.Flush()
		return
	}
	writeHTTPError(bw, http.StatusBadGateway, err.Error(), true)
}

func writeForwardedHTTPResponse(bw *bufio.Writer, req *http.Request, resp *http.Response, reqKeepAlive bool) bool {
	if !req.ProtoAtLeast(1, 1) && len(resp.TransferEncoding) > 0 {
		// HTTP/1.0 clients do not understand chunked transfer coding; stream
		// EOF-delimited body and close the connection instead.
		resp.TransferEncoding = nil
		resp.ContentLength = -1
		reqKeepAlive = false
	}
	noBody := req.Method == http.MethodHead ||
		resp.StatusCode == http.StatusNoContent ||
		resp.StatusCode == http.StatusNotModified
	canKeepAlive := reqKeepAlive && (noBody || resp.ContentLength >= 0 || len(resp.TransferEncoding) > 0)
	resp.Close = !canKeepAlive

	if isStreamingHTTPResponse(resp, noBody) {
		outResp := *resp
		outResp.Body = &flushBeforeReadBody{
			ReadCloser: resp.Body,
			bw:         bw,
		}
		// Hide (*bufio.Writer).ReadFrom so io.CopyBuffer never passes bw's
		// internal buffer slice into flushBeforeReadBody.Read while flushing bw.
		if err := outResp.Write(writerOnly{bw}); err != nil {
			return false
		}
	} else {
		if err := resp.Write(bw); err != nil {
			return false
		}
	}
	if err := bw.Flush(); err != nil {
		return false
	}
	return canKeepAlive
}

func isStreamingHTTPResponse(resp *http.Response, noBody bool) bool {
	if noBody || resp.Body == nil || resp.Body == http.NoBody || resp.ContentLength == 0 {
		return false
	}
	if resp.ContentLength < 0 || len(resp.TransferEncoding) > 0 {
		return true
	}
	return isEventStreamContentType(resp.Header.Get("Content-Type"))
}

func isEventStreamContentType(ct string) bool {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return false
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return strings.EqualFold(mt, "text/event-stream")
	}
	base, _, _ := strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(base), "text/event-stream")
}

// writerOnly hides optional interfaces such as io.ReaderFrom on *bufio.Writer.
type writerOnly struct {
	io.Writer
}

// flushBeforeReadBody flushes buffered HTTP headers and each previously written
// body chunk to the client before blocking on the next Read from upstream.
type flushBeforeReadBody struct {
	io.ReadCloser
	bw *bufio.Writer
}

func (f *flushBeforeReadBody) Read(p []byte) (int, error) {
	if f.bw.Buffered() > 0 {
		if err := f.bw.Flush(); err != nil {
			return 0, err
		}
	}
	return f.ReadCloser.Read(p)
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
