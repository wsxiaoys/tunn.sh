package exit

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMixedProxyHTTPStreamingFlush(t *testing.T) {
	t.Parallel()

	const streamTimeout = 500 * time.Millisecond

	readLineWithTimeout := func(t *testing.T, conn net.Conn, r *bufio.Reader, timeout time.Duration) string {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("ReadString within %v: %v", timeout, err)
		}
		return line
	}

	readResponseWithTimeout := func(t *testing.T, conn net.Conn, br *bufio.Reader, req *http.Request, timeout time.Duration) *http.Response {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatalf("ReadResponse within %v: %v", timeout, err)
		}
		return resp
	}

	newSignal := func() (chan struct{}, func()) {
		ch := make(chan struct{})
		var once sync.Once
		return ch, func() { once.Do(func() { close(ch) }) }
	}

	t.Run("tunn_sse_flushes_headers_and_chunks_before_eof_and_preserves_keepalive", func(t *testing.T) {
		t.Parallel()

		sendFirst, releaseFirst := newSignal()
		sendSecond, releaseSecond := newSignal()
		finish, releaseFinish := newSignal()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/events":
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				flusher, ok := w.(http.Flusher)
				if !ok {
					t.Error("upstream ResponseWriter does not implement http.Flusher")
					return
				}
				flusher.Flush()

				select {
				case <-sendFirst:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: hello\n\n")
				flusher.Flush()

				select {
				case <-sendSecond:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: world\n\n")
				flusher.Flush()

				select {
				case <-finish:
				case <-r.Context().Done():
					return
				}
			case "/after":
				w.Header().Set("Content-Type", "text/plain")
				_, _ = io.WriteString(w, "after-sse")
			default:
				http.NotFound(w, r)
			}
		}))
		defer backend.Close()
		defer releaseFinish()
		defer releaseSecond()
		defer releaseFirst()
		backendAddr := backend.Listener.Addr().String()

		c := NewClient(ClientConfig{})
		defer c.Close()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:   "127.0.0.1:0",
			Client: c,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", backendAddr)
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial proxy: %v", err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		_, err = io.WriteString(conn, "GET http://app.tunn:3000/events HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n")
		if err != nil {
			t.Fatalf("write SSE request: %v", err)
		}

		// 1. Headers must arrive immediately even before the first SSE event is emitted.
		resp := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
			t.Fatalf("Content-Type = %q, want text/event-stream", got)
		}
		if len(resp.TransferEncoding) == 0 || resp.TransferEncoding[0] != "chunked" {
			t.Fatalf("TransferEncoding = %v, want [chunked]", resp.TransferEncoding)
		}

		bodyReader := bufio.NewReader(resp.Body)

		// 2. First small SSE frame (~13 bytes) must arrive immediately before upstream continues.
		releaseFirst()
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "data: hello\n" {
			t.Fatalf("first SSE line = %q, want %q", got, "data: hello\n")
		}
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "\n" {
			t.Fatalf("first SSE blank line = %q, want %q", got, "\n")
		}

		// 3. Second small SSE frame must arrive immediately before upstream closes.
		releaseSecond()
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "data: world\n" {
			t.Fatalf("second SSE line = %q, want %q", got, "data: world\n")
		}
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "\n" {
			t.Fatalf("second SSE blank line = %q, want %q", got, "\n")
		}

		// 4. Close upstream cleanly and verify EOF + keep-alive reuse on the same TCP connection.
		releaseFinish()
		_ = conn.SetReadDeadline(time.Now().Add(streamTimeout))
		rest, err := io.ReadAll(bodyReader)
		_ = conn.SetReadDeadline(time.Time{})
		if err != nil {
			t.Fatalf("drain SSE EOF: %v", err)
		}
		if len(rest) != 0 {
			t.Fatalf("unexpected trailing SSE bytes: %q", string(rest))
		}
		_ = resp.Body.Close()

		_, err = io.WriteString(conn, "GET http://app.tunn:3000/after HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n")
		if err != nil {
			t.Fatalf("write keep-alive follow-up: %v", err)
		}
		resp2 := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
		body2, err := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if err != nil {
			t.Fatalf("read keep-alive follow-up body: %v", err)
		}
		if resp2.StatusCode != http.StatusOK || string(body2) != "after-sse" {
			t.Fatalf("follow-up = (%d, %q), want (200, after-sse)", resp2.StatusCode, string(body2))
		}
	})

	t.Run("chunked_content_length_minus_one_flushes_immediately_both_tunn_and_forward", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name string
			host string
		}{
			{name: "tunn", host: "stream.tunn:4000"},
			{name: "direct_forward", host: "stream.example.test:80"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				finish, releaseFinish := newSignal()

				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/stream":
						w.Header().Set("Content-Type", "text/plain")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, "chunk-one\n")
						if f, ok := w.(http.Flusher); ok {
							f.Flush()
						}
						select {
						case <-finish:
						case <-r.Context().Done():
							return
						}
						_, _ = io.WriteString(w, "chunk-two\n")
					case "/after":
						_, _ = io.WriteString(w, "reused-ok")
					default:
						http.NotFound(w, r)
					}
				}))
				defer backend.Close()
				defer releaseFinish()
				backendAddr := backend.Listener.Addr().String()

				_, addr := startMixedServer(t, MixedConfig{
					Addr:             "127.0.0.1:0",
					DirectWhenNoExit: true,
					DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, "tcp", backendAddr)
					},
					DirectDial: func(ctx context.Context, network, target string) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, network, backendAddr)
					},
				})

				conn, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatalf("Dial proxy: %v", err)
				}
				defer conn.Close()
				br := bufio.NewReader(conn)

				_, err = fmt.Fprintf(conn, "GET http://%s/stream HTTP/1.1\r\nHost: %s\r\n\r\n", tc.host, tc.host)
				if err != nil {
					t.Fatalf("write stream request: %v", err)
				}

				resp := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK || resp.ContentLength != -1 {
					t.Fatalf("status=%d ContentLength=%d, want 200 and -1", resp.StatusCode, resp.ContentLength)
				}
				if len(resp.TransferEncoding) == 0 || resp.TransferEncoding[0] != "chunked" {
					t.Fatalf("TransferEncoding = %v, want [chunked]", resp.TransferEncoding)
				}

				bodyReader := bufio.NewReader(resp.Body)
				if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "chunk-one\n" {
					t.Fatalf("first chunk = %q, want %q", got, "chunk-one\n")
				}

				releaseFinish()
				_ = conn.SetReadDeadline(time.Now().Add(streamTimeout))
				rest, err := io.ReadAll(bodyReader)
				_ = conn.SetReadDeadline(time.Time{})
				if err != nil {
					t.Fatalf("read second chunk: %v", err)
				}
				if string(rest) != "chunk-two\n" {
					t.Fatalf("second chunk = %q, want %q", string(rest), "chunk-two\n")
				}
				_ = resp.Body.Close()

				// Verify keep-alive reuse after completed chunked stream.
				_, err = fmt.Fprintf(conn, "GET http://%s/after HTTP/1.1\r\nHost: %s\r\n\r\n", tc.host, tc.host)
				if err != nil {
					t.Fatalf("write after request: %v", err)
				}
				resp2 := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
				body2, err := io.ReadAll(resp2.Body)
				_ = resp2.Body.Close()
				if err != nil {
					t.Fatalf("read after body: %v", err)
				}
				if resp2.StatusCode != http.StatusOK || string(body2) != "reused-ok" {
					t.Fatalf("after = (%d, %q), want (200, reused-ok)", resp2.StatusCode, string(body2))
				}
			})
		}
	})

	t.Run("fixed_length_event_stream_flushes_immediately_and_preserves_keepalive", func(t *testing.T) {
		t.Parallel()

		finish, releaseFinish := newSignal()
		const part1 = "data: part1\n\n"
		const part2 = "data: part2\n\n"

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/fixed-sse":
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Content-Length", strconv.Itoa(len(part1)+len(part2)))
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, part1)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				select {
				case <-finish:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, part2)
			case "/after":
				_, _ = io.WriteString(w, "fixed-reused")
			default:
				http.NotFound(w, r)
			}
		}))
		defer backend.Close()
		defer releaseFinish()
		backendAddr := backend.Listener.Addr().String()

		c := NewClient(ClientConfig{})
		defer c.Close()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:   "127.0.0.1:0",
			Client: c,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", backendAddr)
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial proxy: %v", err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		_, err = io.WriteString(conn, "GET http://app.tunn:3000/fixed-sse HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n")
		if err != nil {
			t.Fatalf("write fixed-sse request: %v", err)
		}

		resp := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(part1)+len(part2)) {
			t.Fatalf("status=%d ContentLength=%d, want 200 and %d", resp.StatusCode, resp.ContentLength, len(part1)+len(part2))
		}

		bodyReader := bufio.NewReader(resp.Body)
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "data: part1\n" {
			t.Fatalf("part1 line = %q, want %q", got, "data: part1\n")
		}
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "\n" {
			t.Fatalf("part1 blank = %q, want %q", got, "\n")
		}

		releaseFinish()
		_ = conn.SetReadDeadline(time.Now().Add(streamTimeout))
		rest, err := io.ReadAll(bodyReader)
		_ = conn.SetReadDeadline(time.Time{})
		if err != nil {
			t.Fatalf("read part2: %v", err)
		}
		if string(rest) != part2 {
			t.Fatalf("part2 = %q, want %q", string(rest), part2)
		}
		_ = resp.Body.Close()

		_, err = io.WriteString(conn, "GET http://app.tunn:3000/after HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n")
		if err != nil {
			t.Fatalf("write after request: %v", err)
		}
		resp2 := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
		body2, err := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if err != nil {
			t.Fatalf("read after body: %v", err)
		}
		if resp2.StatusCode != http.StatusOK || string(body2) != "fixed-reused" {
			t.Fatalf("after = (%d, %q), want (200, fixed-reused)", resp2.StatusCode, string(body2))
		}
	})

	t.Run("http10_eof_delimited_stream_flushes_immediately_without_chunked", func(t *testing.T) {
		t.Parallel()

		finish, releaseFinish := newSignal()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: http10-first\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "data: http10-last\n\n")
		}))
		defer backend.Close()
		defer releaseFinish()
		backendAddr := backend.Listener.Addr().String()

		c := NewClient(ClientConfig{})
		defer c.Close()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:   "127.0.0.1:0",
			Client: c,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", backendAddr)
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial proxy: %v", err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		_, err = io.WriteString(conn, "GET http://app.tunn:3000/events HTTP/1.0\r\nHost: app.tunn:3000\r\n\r\n")
		if err != nil {
			t.Fatalf("write HTTP/1.0 request: %v", err)
		}

		resp := readResponseWithTimeout(t, conn, br, &http.Request{Method: http.MethodGet}, streamTimeout)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTP/1.0 status = %d, want 200", resp.StatusCode)
		}
		if len(resp.TransferEncoding) != 0 {
			t.Fatalf("HTTP/1.0 TransferEncoding = %v, want empty", resp.TransferEncoding)
		}

		bodyReader := bufio.NewReader(resp.Body)
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "data: http10-first\n" {
			t.Fatalf("HTTP/1.0 first line = %q, want %q", got, "data: http10-first\n")
		}
		if got := readLineWithTimeout(t, conn, bodyReader, streamTimeout); got != "\n" {
			t.Fatalf("HTTP/1.0 blank line = %q, want %q", got, "\n")
		}

		releaseFinish()
		_ = conn.SetReadDeadline(time.Now().Add(streamTimeout))
		rest, err := io.ReadAll(bodyReader)
		_ = conn.SetReadDeadline(time.Time{})
		if err != nil {
			t.Fatalf("HTTP/1.0 read tail: %v", err)
		}
		if string(rest) != "data: http10-last\n\n" {
			t.Fatalf("HTTP/1.0 tail = %q, want %q", string(rest), "data: http10-last\n\n")
		}
	})

	t.Run("no_body_responses_with_event_stream_preserve_keepalive", func(t *testing.T) {
		t.Parallel()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/head-sse":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
			case "/204":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusNoContent)
			case "/304":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusNotModified)
			case "/ok":
				_, _ = io.WriteString(w, "ok")
			default:
				http.NotFound(w, r)
			}
		}))
		defer backend.Close()
		backendAddr := backend.Listener.Addr().String()

		c := NewClient(ClientConfig{})
		defer c.Close()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:   "127.0.0.1:0",
			Client: c,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", backendAddr)
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial proxy: %v", err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		for _, tc := range []struct {
			method     string
			path       string
			wantStatus int
			wantBody   string
		}{
			{http.MethodHead, "/head-sse", http.StatusOK, ""},
			{http.MethodGet, "/204", http.StatusNoContent, ""},
			{http.MethodGet, "/304", http.StatusNotModified, ""},
			{http.MethodGet, "/ok", http.StatusOK, "ok"},
		} {
			_, err := fmt.Fprintf(conn, "%s http://app.tunn:3000%s HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n", tc.method, tc.path)
			if err != nil {
				t.Fatalf("write %s %s: %v", tc.method, tc.path, err)
			}
			resp := readResponseWithTimeout(t, conn, br, &http.Request{Method: tc.method}, streamTimeout)
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read %s %s: %v", tc.method, tc.path, err)
			}
			if resp.StatusCode != tc.wantStatus || string(body) != tc.wantBody {
				t.Fatalf("%s %s = (%d, %q), want (%d, %q)", tc.method, tc.path, resp.StatusCode, string(body), tc.wantStatus, tc.wantBody)
			}
		}
	})
}
