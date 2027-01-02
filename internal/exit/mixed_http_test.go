package exit

import (
	"bufio"
	"context"
	"errors"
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

	"tunn.sh/internal/httprewrite"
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

func TestMixedProxyHTTPInterim1xx(t *testing.T) {
	t.Parallel()

	const timeout = 2 * time.Second

	readResp := func(t *testing.T, conn net.Conn, br *bufio.Reader, req *http.Request) *http.Response {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		return resp
	}

	t.Run("tunn_103_then_200_flushes_and_preserves_keepalive", func(t *testing.T) {
		t.Parallel()

		releaseFinal := make(chan struct{})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					req, err := http.ReadRequest(bufio.NewReader(c))
					if err != nil {
						return
					}
					_ = req.Body.Close()
					switch req.URL.Path {
					case "/early":
						// Emit 103 and wait for the client to receive it before sending 200,
						// proving bw.Flush() runs after each forwarded 1xx.
						_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </app.css>; rel=preload\r\n\r\n")
						<-releaseFinal
						_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello")
					case "/coalesced":
						// Emit 103 + 102 + 200 in a single write, proving the lifted
						// bufio.Reader preserves already-buffered bytes across iterations.
						_, _ = io.WriteString(c,
							"HTTP/1.1 103 Early Hints\r\nLink: </a.js>; rel=preload\r\n\r\n"+
								"HTTP/1.1 102 Processing\r\n\r\n"+
								"HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\ncoalesced",
						)
					}
				}(c)
			}
		}()

		var (
			mu       sync.Mutex
			statuses []int
		)
		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", ln.Addr().String())
			},
			ShouldRewriteTunn: func(host string, port uint16) bool { return true },
			OnTunnHTTPResponse: func(_ string, statusCode int) {
				mu.Lock()
				statuses = append(statuses, statusCode)
				mu.Unlock()
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		// Request 1: gated 103 -> 200.
		if _, err := io.WriteString(conn, "GET http://app.tunn:3000/early HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		r103 := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
		_ = r103.Body.Close()
		if r103.StatusCode != http.StatusEarlyHints {
			t.Fatalf("first response = %d, want 103", r103.StatusCode)
		}
		if got := r103.Header.Get("Link"); got != "</app.css>; rel=preload" {
			t.Fatalf("103 Link = %q, want </app.css>; rel=preload", got)
		}
		if got := r103.Header.Get("X-Tunn-Rewrite-Host"); got != "" {
			t.Fatalf("103 carried unexpected X-Tunn-Rewrite-Host = %q", got)
		}

		close(releaseFinal)
		r200 := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
		body1, err := io.ReadAll(r200.Body)
		_ = r200.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if r200.StatusCode != http.StatusOK || string(body1) != "hello" {
			t.Fatalf("final 1 = (%d, %q), want (200, hello)", r200.StatusCode, string(body1))
		}
		if got := r200.Header.Get("X-Tunn-Rewrite-Host"); got != "localhost:3000" {
			t.Fatalf("200 X-Tunn-Rewrite-Host = %q, want localhost:3000", got)
		}

		// Request 2 on the same keep-alive connection: coalesced 103 + 102 + 200.
		if _, err := io.WriteString(conn, "GET http://app.tunn:3000/coalesced HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		for _, want := range []int{http.StatusEarlyHints, http.StatusProcessing} {
			ri := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
			_ = ri.Body.Close()
			if ri.StatusCode != want {
				t.Fatalf("coalesced interim = %d, want %d", ri.StatusCode, want)
			}
		}
		r2 := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
		body2, err := io.ReadAll(r2.Body)
		_ = r2.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if r2.StatusCode != http.StatusOK || string(body2) != "coalesced" {
			t.Fatalf("final 2 = (%d, %q), want (200, coalesced)", r2.StatusCode, string(body2))
		}

		mu.Lock()
		gotStatuses := append([]int(nil), statuses...)
		mu.Unlock()
		if len(gotStatuses) != 2 || gotStatuses[0] != http.StatusOK || gotStatuses[1] != http.StatusOK {
			t.Fatalf("OnTunnHTTPResponse statuses = %v, want [200 200]", gotStatuses)
		}
	})

	t.Run("tunn_103_then_101_websocket_upgrade", func(t *testing.T) {
		t.Parallel()

		release101 := make(chan struct{})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			_ = req.Body.Close()
			_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </ws>; rel=preconnect\r\n\r\n")
			<-release101
			// Coalesce 101 and initial post-upgrade server frame in one write.
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nserver-hello\n")
			_, _ = io.Copy(c, br)
		}()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", ln.Addr().String())
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		reqRaw := "GET http://app.tunn:3000/ws HTTP/1.1\r\nHost: app.tunn:3000\r\nConnection: keep-alive, Upgrade\r\nUpgrade: websocket\r\n\r\n"
		if _, err := io.WriteString(conn, reqRaw); err != nil {
			t.Fatal(err)
		}

		r103 := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
		_ = r103.Body.Close()
		if r103.StatusCode != http.StatusEarlyHints {
			t.Fatalf("first upgrade response = %d, want 103", r103.StatusCode)
		}

		close(release101)
		r101 := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
		_ = r101.Body.Close()
		if r101.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("upgrade response = %d, want 101", r101.StatusCode)
		}

		_ = conn.SetDeadline(time.Now().Add(timeout))
		greet, err := br.ReadString('\n')
		if err != nil || greet != "server-hello\n" {
			t.Fatalf("post-upgrade greeting = (%q, %v), want server-hello", greet, err)
		}
		if _, err := io.WriteString(conn, "client-ping\n"); err != nil {
			t.Fatal(err)
		}
		echo, err := br.ReadString('\n')
		if err != nil || echo != "client-ping\n" {
			t.Fatalf("post-upgrade echo = (%q, %v), want client-ping", echo, err)
		}
	})

	t.Run("http10_suppresses_1xx", func(t *testing.T) {
		t.Parallel()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			req, err := http.ReadRequest(bufio.NewReader(c))
			if err != nil {
				return
			}
			_ = req.Body.Close()
			_, _ = io.WriteString(c,
				"HTTP/1.1 103 Early Hints\r\nLink: </a.css>; rel=preload\r\n\r\n"+
					"HTTP/1.1 100 Continue\r\n\r\n"+
					"HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\nhttp10!",
			)
		}()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", ln.Addr().String())
			},
		})

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		if _, err := io.WriteString(conn, "GET http://app.tunn:3000/v10 HTTP/1.0\r\nHost: app.tunn:3000\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp := readResp(t, conn, br, &http.Request{Method: http.MethodGet})
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != "http10!" {
			t.Fatalf("HTTP/1.0 response = (%d, %q), want (200, http10!) with 1xx suppressed", resp.StatusCode, string(body))
		}
	})

	t.Run("too_many_1xx_capped", func(t *testing.T) {
		t.Parallel()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					req, err := http.ReadRequest(bufio.NewReader(c))
					if err != nil {
						return
					}
					_ = req.Body.Close()
					for range httprewrite.MaxInterimResponses + 2 {
						if _, err := io.WriteString(c, "HTTP/1.1 103 Early Hints\r\n\r\n"); err != nil {
							return
						}
					}
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				}(c)
			}
		}()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", ln.Addr().String())
			},
		})

		// HTTP/1.1 client sees MaxInterimResponses 103s followed by 502 Bad Gateway.
		conn11, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn11.Close()
		br11 := bufio.NewReader(conn11)
		if _, err := io.WriteString(conn11, "GET http://app.tunn:3000/loop HTTP/1.1\r\nHost: app.tunn:3000\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		for i := range httprewrite.MaxInterimResponses {
			ri := readResp(t, conn11, br11, &http.Request{Method: http.MethodGet})
			_ = ri.Body.Close()
			if ri.StatusCode != http.StatusEarlyHints {
				t.Fatalf("http11 interim #%d = %d, want 103", i+1, ri.StatusCode)
			}
		}
		rErr11 := readResp(t, conn11, br11, &http.Request{Method: http.MethodGet})
		_ = rErr11.Body.Close()
		if rErr11.StatusCode != http.StatusBadGateway {
			t.Fatalf("http11 overflow status = %d, want 502", rErr11.StatusCode)
		}

		// HTTP/1.0 client suppresses all 103s and receives 502 Bad Gateway directly.
		conn10, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn10.Close()
		br10 := bufio.NewReader(conn10)
		if _, err := io.WriteString(conn10, "GET http://app.tunn:3000/loop HTTP/1.0\r\nHost: app.tunn:3000\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		rErr10 := readResp(t, conn10, br10, &http.Request{Method: http.MethodGet})
		_ = rErr10.Body.Close()
		if rErr10.StatusCode != http.StatusBadGateway {
			t.Fatalf("http10 overflow status = %d, want 502", rErr10.StatusCode)
		}
	})
}

func TestMixedProxyHTTPProxyErrorHeader(t *testing.T) {
	t.Parallel()

	upstream502 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/spoof" {
			w.Header().Set(proxyErrorHeader, "1")
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "<html><body>upstream nginx 502</body></html>")
	}))
	t.Cleanup(upstream502.Close)
	upstreamAddr := upstream502.Listener.Addr().String()

	sendRequest := func(t *testing.T, proxyAddr, rawReq string) (*http.Response, string) {
		t.Helper()
		conn, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatalf("Dial proxy: %v", err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, rawReq); err != nil {
			t.Fatalf("write request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return resp, string(body)
	}

	t.Run("tunn_dial_error_sets_proxy_error_header", func(t *testing.T) {
		t.Parallel()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				return nil, errors.New("ssh: rejected: connect failed (connection refused)")
			},
		})

		resp, body := sendRequest(t, addr, "GET http://workstation-a.tunn:17318/ HTTP/1.1\r\nHost: workstation-a.tunn:17318\r\nConnection: close\r\n\r\n")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if got := resp.Header.Get(proxyErrorHeader); got != "1" {
			t.Fatalf("%s = %q, want 1", proxyErrorHeader, got)
		}
		if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
			t.Fatalf("Content-Type = %q, want text/plain", got)
		}
		if !strings.Contains(body, "connect failed") {
			t.Fatalf("body = %q, want dial error message", body)
		}
	})

	t.Run("formatted_tunn_dial_error_sets_proxy_error_header", func(t *testing.T) {
		t.Parallel()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				return nil, errors.New("node offline")
			},
			FormatTunnHTTPError: func(node string, port uint16, err error) (int, string, string) {
				return http.StatusBadGateway, "text/html; charset=utf-8", fmt.Sprintf("<h1>%s:%d down</h1>", node, port)
			},
		})

		resp, body := sendRequest(t, addr, "GET http://workstation-a.tunn:17318/ HTTP/1.1\r\nHost: workstation-a.tunn:17318\r\nConnection: close\r\n\r\n")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if got := resp.Header.Get(proxyErrorHeader); got != "1" {
			t.Fatalf("%s = %q, want 1", proxyErrorHeader, got)
		}
		if !strings.Contains(body, "workstation-a:17318 down") {
			t.Fatalf("body = %q, want formatted HTML body", body)
		}
	})

	t.Run("non_tunn_dial_error_sets_proxy_error_header", func(t *testing.T) {
		t.Parallel()

		c := NewClient(ClientConfig{})
		t.Cleanup(func() { _ = c.Close() })

		_, addr := startMixedServer(t, MixedConfig{
			Addr:   "127.0.0.1:0",
			Client: c,
		})

		resp, _ := sendRequest(t, addr, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if got := resp.Header.Get(proxyErrorHeader); got != "1" {
			t.Fatalf("%s = %q, want 1", proxyErrorHeader, got)
		}
	})

	t.Run("upstream_tunn_502_does_not_carry_proxy_error_header", func(t *testing.T) {
		t.Parallel()

		_, addr := startMixedServer(t, MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", upstreamAddr)
			},
		})

		for _, path := range []string{"/custom-502", "/spoof"} {
			resp, body := sendRequest(t, addr, fmt.Sprintf("GET http://workstation-a.tunn:8080%s HTTP/1.1\r\nHost: workstation-a.tunn:8080\r\nConnection: close\r\n\r\n", path))
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("%s status = %d, want 502", path, resp.StatusCode)
			}
			if got := resp.Header.Get(proxyErrorHeader); got != "" {
				t.Fatalf("%s %s = %q, want empty for upstream 502", path, proxyErrorHeader, got)
			}
			if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
				t.Fatalf("%s Content-Type = %q, want text/html", path, got)
			}
			if !strings.Contains(body, "upstream nginx 502") {
				t.Fatalf("%s body = %q, want upstream HTML", path, body)
			}
		}
	})

	t.Run("upstream_direct_502_does_not_carry_proxy_error_header", func(t *testing.T) {
		t.Parallel()

		sess := &fakeExitSession{
			node: "exit-a",
			dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", upstreamAddr)
			},
		}
		c := newSelectedClient(t, "exit-a", DialResult{Session: sess, PathKind: "direct"})
		_, addr := startMixedServer(t, MixedConfig{
			Addr:   "127.0.0.1:0",
			Client: c,
		})

		resp, body := sendRequest(t, addr, "GET http://example.com/custom-502 HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", resp.StatusCode)
		}
		if got := resp.Header.Get(proxyErrorHeader); got != "" {
			t.Fatalf("%s = %q, want empty for upstream 502", proxyErrorHeader, got)
		}
		if !strings.Contains(body, "upstream nginx 502") {
			t.Fatalf("body = %q, want upstream HTML", body)
		}
	})
}
