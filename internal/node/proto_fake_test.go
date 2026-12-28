package node

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
)

// fakeProtoStream is a configurable in-memory muxer.ProtoStream implementing
// the optional ProtoReplayer, ProtoUnit, ProtoFocuser, ProtoContextFocuser,
// ProtoSizeReleaser, and ProtoSizer interfaces for unit testing session.runProto
// and control-channel operations.
type fakeProtoStream struct {
	id string
	pr *io.PipeReader
	pw *io.PipeWriter

	mu           sync.Mutex
	writes       []string
	sizes        [][2]uint16
	events       []string
	focusCount   int
	blurCount    int
	releaseCount int
	curCols      uint16
	curRows      uint16
	closed       bool

	onResize       func(cols, rows uint16) error
	onReplay       func(ctx context.Context, st *fakeProtoStream) ([]byte, error)
	onFocusContext func(ctx context.Context) error
	onBlurContext  func(ctx context.Context) error
}

func newFakeProtoStream(id string) *fakeProtoStream {
	pr, pw := io.Pipe()
	return &fakeProtoStream{id: id, pr: pr, pw: pw}
}

func (f *fakeProtoStream) UnitID() string { return f.id }

func (f *fakeProtoStream) Read(p []byte) (int, error) { return f.pr.Read(p) }

func (f *fakeProtoStream) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.writes = append(f.writes, string(p))
	f.mu.Unlock()
	// Echo back with unit prefix so tests can verify which stream received input.
	_, err := f.pw.Write([]byte("[" + f.id + "]" + string(p)))
	return len(p), err
}

func (f *fakeProtoStream) Resize(cols, rows uint16) error {
	if f.onResize != nil {
		if err := f.onResize(cols, rows); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.sizes = append(f.sizes, [2]uint16{cols, rows})
	f.events = append(f.events, "resize")
	f.curCols, f.curRows = cols, rows
	f.mu.Unlock()
	return nil
}

func (f *fakeProtoStream) Focus() error {
	f.mu.Lock()
	f.focusCount++
	f.events = append(f.events, "focus")
	f.mu.Unlock()
	return nil
}

func (f *fakeProtoStream) Blur() error {
	f.mu.Lock()
	f.blurCount++
	f.events = append(f.events, "blur")
	f.mu.Unlock()
	return nil
}

func (f *fakeProtoStream) FocusContext(ctx context.Context) error {
	if f.onFocusContext != nil {
		return f.onFocusContext(ctx)
	}
	return f.Focus()
}

func (f *fakeProtoStream) BlurContext(ctx context.Context) error {
	if f.onBlurContext != nil {
		return f.onBlurContext(ctx)
	}
	return f.Blur()
}

func (f *fakeProtoStream) Replay(ctx context.Context) ([]byte, error) {
	f.mu.Lock()
	f.events = append(f.events, "replay")
	onReplay := f.onReplay
	f.mu.Unlock()
	if onReplay != nil {
		return onReplay(ctx, f)
	}
	return nil, nil
}

func (f *fakeProtoStream) ReleaseSize() error {
	f.mu.Lock()
	f.releaseCount++
	f.mu.Unlock()
	return nil
}

func (f *fakeProtoStream) CurrentSize() (uint16, uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.curCols, f.curRows
}

func (f *fakeProtoStream) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	_ = f.pw.Close()
	return f.pr.Close()
}

func (f *fakeProtoStream) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeProtoStream) snapshotEvents() ([]string, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...), f.focusCount, f.blurCount
}

// fakeProtoSource is a configurable muxer.ProtoSource + muxer.UnitFallbacker
// for unit tests.
type fakeProtoSource struct {
	mu      sync.Mutex
	opened  []string
	queries []muxer.Query
	streams map[string]*fakeProtoStream

	defaultID   string
	fixedStream *fakeProtoStream
	onSource    func(ctx context.Context, q muxer.Query, id string) error
	onReplay    func(ctx context.Context, st *fakeProtoStream) ([]byte, error)
	onFallback  func(closedUnit string) string
}

func (s *fakeProtoSource) stream(id string) *fakeProtoStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[id]
}

func (s *fakeProtoSource) openedOrder() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.opened...)
}

func (s *fakeProtoSource) Source(ctx context.Context, q muxer.Query, id string) (muxer.ProtoStream, error) {
	s.mu.Lock()
	s.opened = append(s.opened, id)
	s.queries = append(s.queries, q)
	onSource := s.onSource
	fixed := s.fixedStream
	defaultID := s.defaultID
	onReplay := s.onReplay
	s.mu.Unlock()

	if onSource != nil {
		if err := onSource(ctx, q, id); err != nil {
			return nil, err
		}
	}
	if fixed != nil {
		return fixed, nil
	}
	resolved := id
	if resolved == "" {
		if defaultID != "" {
			resolved = defaultID
		} else {
			resolved = "block:1"
		}
	}
	st := newFakeProtoStream(resolved)
	st.onReplay = onReplay
	s.mu.Lock()
	if s.streams == nil {
		s.streams = map[string]*fakeProtoStream{}
	}
	s.streams[resolved] = st
	s.mu.Unlock()
	return st, nil
}

func (s *fakeProtoSource) FallbackUnit(_ context.Context, _ muxer.Query, closedUnit string) string {
	if s.onFallback == nil {
		return ""
	}
	return s.onFallback(closedUnit)
}

func newProtoTestSession(t *testing.T, shell string, cols, rows uint32) (*session, *fakeSSHChannel) {
	t.Helper()
	srv := newInnerServer(hostKey(t), shell)
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: cols, Rows: rows},
		done: make(chan struct{}),
	}
	return sess, ch
}

func hangupAndWait(t *testing.T, sess *session) {
	t.Helper()
	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

func sessionSelectedUnit(sess *session) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.selectedUnit
}
