package dial

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/x/link/resume"
	"tunn.sh/internal/x/netiface"
)

type pipeDuplex struct{ net.Conn }

func (d pipeDuplex) CloseWrite() error { return nil }

type notifyWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	once sync.Once
	seen chan struct{}
}

func (w *notifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if n > 0 {
		w.once.Do(func() { close(w.seen) })
	}
	return n, err
}

func (w *notifyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestPipeResumeNoGoroutineLeakOnEOF verifies that when pipeResume exits
// normally on remote EOF while the caller's context stays uncancelled, no
// context-watcher goroutine leaks waiting on ctx.Done().
//
// Inside testing/synctest.Test, any goroutine spawned in the bubble that is
// still blocked when the bubble returns fails the test immediately.
func TestPipeResumeNoGoroutineLeakOnEOF(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Keep parentCtx uncancelled across the entire synctest bubble so a
		// leaked `go func() { <-ctx.Done(); _ = cl.Close() }()` stays blocked
		// and trips synctest's goroutine-leak detector.
		parentCtx, parentCancel := context.WithCancel(context.Background())
		_ = parentCancel

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()

		cConn, sConn := net.Pipe()
		defer sConn.Close()

		out := &notifyWriter{seen: make(chan struct{})}

		go func() {
			_ = mgr.Serve(sConn)
		}()
		go func() {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(vc, "bye")
			<-out.seen
			_ = vc.Close()
		}()

		r := &runner{
			cfg: Config{
				Stdin:  strings.NewReader(""),
				Stdout: out,
				Log:    io.Discard,
				Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
					return nil, func() {}
				},
			},
			localAddrsFn: func() []netiface.Addr { return nil },
			upgradeKick:  make(chan struct{}, 1),
			degradeWake:  make(chan struct{}, 1),
		}

		w := &winner{
			kind: "direct",
			rw:   pipeDuplex{cConn},
		}
		if err := r.pipeResume(parentCtx, w, nil); err != nil {
			t.Fatalf("pipeResume returned %v, want nil", err)
		}
		if got := out.String(); got != "bye" {
			t.Fatalf("stdout = %q, want %q", got, "bye")
		}
		// Close mgr and sConn before the bubble returns so server-side
		// goroutines exit cleanly; parentCtx remains uncancelled.
		_ = mgr.Close()
		_ = sConn.Close()
		synctest.Wait()
	})
}
