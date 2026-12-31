// Go SFTP subsystem for cmd/libtunn built on top of sshapi.go's *ssh.Client
// session registry using github.com/pkg/sftp.
//
// Kept out of export.go (no import "C") so independent sftp_id lifecycles,
// metadata/small-file ops, disk-streaming transfers, max_bytes enforcement,
// cancellation, and partial-file cleanup can be unit- and integration-tested
// directly under `go test -race` and CGO_ENABLED=0.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	posixpath "path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	sftpDefaultOpenTimeout = 10 * time.Second

	// sftpDefaultOpTimeout bounds synchronous metadata/mutation SFTP RPCs
	// (list, stat, resolve, mkdir, rename, delete) when timeout_ms is omitted.
	sftpDefaultOpTimeout = 15 * time.Second

	// sftpDefaultReadOpTimeout bounds synchronous small-file read ops when
	// timeout_ms is omitted.
	sftpDefaultReadOpTimeout = 30 * time.Second

	// sftpMaxAbandonedOps caps timed-out (still-blocked) sshSftpOp goroutines
	// per sshSftpHandle before closing ONLY h.client.Close() to unblock stuck
	// pkg/sftp RPCs without affecting the parent SSH session.
	sftpMaxAbandonedOps = 4

	// sftpTransferChunkBytes bounds in-memory chunk size for disk-streaming
	// download_to_file / upload_from_file transfers and chunked sshSftpOp reads.
	sftpTransferChunkBytes = 64 * 1024

	// sftpProgressMinBytes and sftpProgressInterval throttle progress event
	// emission so large transfers do not flood the Dart isolate.
	sftpProgressMinBytes = 64 * 1024
	sftpProgressInterval = 50 * time.Millisecond
)

// Canonical SFTP error codes (in addition to sshErr* constants in sshapi.go).
const (
	sftpErrNoSuchFile       = "no_such_file"
	sftpErrPermissionDenied = "permission_denied"
	sftpErrFailure          = "sftp_failure"
	sftpErrTooLarge         = "too_large"
	sftpErrIOError          = "io_error"
)

var (
	errSftpTooLarge = errors.New("sftp: file exceeds max_bytes")
)

type sftpTooLargeError struct {
	bytesRead int64
	maxBytes  int64
}

func (e *sftpTooLargeError) Error() string {
	return fmt.Sprintf("sftp: file exceeds max_bytes (%d > %d)", e.bytesRead, e.maxBytes)
}

func (e *sftpTooLargeError) Unwrap() error { return errSftpTooLarge }

type sftpLocalIOError struct {
	err error
}

func (e *sftpLocalIOError) Error() string { return e.err.Error() }
func (e *sftpLocalIOError) Unwrap() error { return e.err }

// sshSftpOpenTimeout bounds opening a new *sftp.Client channel; tests can
// shorten it to verify timeout and abandonment cleanup deterministically.
var sshSftpOpenTimeout = sftpDefaultOpenTimeout

// sshSftpOpDefaultTimeout bounds non-read sshSftpOp calls when timeout_ms is
// omitted; tests can shorten it.
var sshSftpOpDefaultTimeout = sftpDefaultOpTimeout

// sshSftpReadOpDefaultTimeout bounds read sshSftpOp calls when timeout_ms is
// omitted; tests can shorten it.
var sshSftpReadOpDefaultTimeout = sftpDefaultReadOpTimeout

// sshSftpMaxAbandonedOps is the per-handle abandoned-op threshold that closes
// ONLY h.client.Close(); tests can lower it.
var sshSftpMaxAbandonedOps = sftpMaxAbandonedOps

// sftpSessionWriteCloser binds an *sftp.Client's outbound pipe to its
// underlying *ssh.Session so Close() closes the SFTP subsystem channel
// (SSH_MSG_CHANNEL_CLOSE + local stdout EOF) rather than merely half-closing
// stdin (SSH_MSG_CHANNEL_EOF). This ensures h.client.Close() immediately
// unblocks stuck pkg/sftp RPCs even when the remote sftp-server is wedged
// (e.g. hung NFS mount), without affecting the parent *ssh.Client.
type sftpSessionWriteCloser struct {
	w    io.Writer
	sess *ssh.Session
}

func (s *sftpSessionWriteCloser) Write(p []byte) (int, error) {
	return s.w.Write(p)
}

func (s *sftpSessionWriteCloser) Close() error {
	return s.sess.Close()
}

// sftpNewClient constructs an *sftp.Client over an existing *ssh.Client; tests
// can swap it to inject stalled or failing channel opens.
var sftpNewClient = func(c *ssh.Client) (*sftp.Client, error) {
	s, err := c.NewSession()
	if err != nil {
		return nil, err
	}
	pw, err := s.StdinPipe()
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	pr, err := s.StdoutPipe()
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	perr, err := s.StderrPipe()
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.RequestSubsystem("sftp"); err != nil {
		_ = s.Close()
		return nil, err
	}
	go func() {
		_, _ = io.Copy(io.Discard, perr)
	}()
	sc, err := sftp.NewClientPipe(pr, &sftpSessionWriteCloser{w: pw, sess: s})
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return sc, nil
}

type sshSftpOpenReply struct {
	SftpID uint64 `json:"sftp_id"`
}

type sshSftpErrorReply struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	BytesRead int64  `json:"bytes_read,omitempty"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
}

type sshSftpEntry struct {
	Name        string  `json:"name"`
	Path        string  `json:"path"`
	Kind        string  `json:"kind"`
	Size        int64   `json:"size"`
	ModifiedMs  *int64  `json:"modified_ms,omitempty"`
	Permissions *uint32 `json:"permissions,omitempty"`
}

type sshSftpOpRequest struct {
	Op        string `json:"op"`
	Path      string `json:"path,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	IsDir     bool   `json:"is_dir,omitempty"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

type sshSftpListReply struct {
	Entries []sshSftpEntry `json:"entries"`
}

type sshSftpStatReply struct {
	Entry sshSftpEntry `json:"entry"`
}

type sshSftpResolveReply struct {
	Path string `json:"path"`
}

type sshSftpReadReply struct {
	DataB64 string `json:"data_b64"`
}

type sshSftpOKReply struct {
	OK bool `json:"ok"`
}

type sshSftpTransferRequest struct {
	Op         string `json:"op"`
	RemotePath string `json:"remote_path"`
	LocalPath  string `json:"local_path"`
	MaxBytes   int64  `json:"max_bytes,omitempty"`
}

type sshSftpTransferReply struct {
	TransferID uint64 `json:"transfer_id"`
}

type sshSftpProgressEvent struct {
	Event string `json:"event"`
	Bytes int64  `json:"bytes"`
	Total *int64 `json:"total,omitempty"`
}

type sshSftpDoneEvent struct {
	Event string `json:"event"`
	Bytes int64  `json:"bytes"`
}

type sshSftpTransferErrorEvent struct {
	Event     string `json:"event"`
	Code      string `json:"code"`
	Error     string `json:"error"`
	BytesRead int64  `json:"bytes_read,omitempty"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
}

func sshSftpErrorJSON(code string, err error) string {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if code == "" {
		code = sshErrInternalError
	}
	var tooLarge *sftpTooLargeError
	if errors.As(err, &tooLarge) {
		return jsonString(sshSftpErrorReply{
			Error:     msg,
			Code:      sftpErrTooLarge,
			BytesRead: tooLarge.bytesRead,
			MaxBytes:  tooLarge.maxBytes,
		})
	}
	return jsonString(sshSftpErrorReply{Error: msg, Code: code})
}

func sshSftpProgressEventJSON(written int64, total *int64) string {
	return jsonString(sshSftpProgressEvent{
		Event: "progress",
		Bytes: written,
		Total: total,
	})
}

func sshSftpDoneEventJSON(written int64) string {
	return jsonString(sshSftpDoneEvent{
		Event: "done",
		Bytes: written,
	})
}

func sshSftpTransferErrorEventJSON(code, msg string, bytesRead, maxBytes int64) string {
	if code == "" {
		code = sftpErrIOError
	}
	return jsonString(sshSftpTransferErrorEvent{
		Event:     "error",
		Code:      code,
		Error:     msg,
		BytesRead: bytesRead,
		MaxBytes:  maxBytes,
	})
}

func classifySFTPErrorCode(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, errSftpTooLarge) {
		return sftpErrTooLarge, true
	}
	if errors.Is(err, errSSHInvalidRequest) {
		return sshErrInvalidRequest, true
	}
	if errors.Is(err, errSSHSessionClosed) {
		return sshErrSessionClosed, true
	}
	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) {
		switch statusErr.FxCode() {
		case sftp.ErrSSHFxNoSuchFile:
			return sftpErrNoSuchFile, true
		case sftp.ErrSSHFxPermissionDenied:
			return sftpErrPermissionDenied, true
		case sftp.ErrSSHFxNoConnection, sftp.ErrSSHFxConnectionLost:
			return sshErrSessionClosed, true
		default:
			return sftpErrFailure, true
		}
	}
	if errors.Is(err, sftp.ErrSSHFxNoSuchFile) || errors.Is(err, os.ErrNotExist) {
		return sftpErrNoSuchFile, true
	}
	if errors.Is(err, sftp.ErrSSHFxPermissionDenied) || errors.Is(err, os.ErrPermission) {
		return sftpErrPermissionDenied, true
	}
	if errors.Is(err, sftp.ErrSSHFxFailure) ||
		errors.Is(err, sftp.ErrSSHFxBadMessage) ||
		errors.Is(err, sftp.ErrSSHFxOpUnsupported) {
		return sftpErrFailure, true
	}
	if errors.Is(err, sftp.ErrSSHFxNoConnection) || errors.Is(err, sftp.ErrSSHFxConnectionLost) {
		return sshErrSessionClosed, true
	}
	return "", false
}

func classifySFTPOpError(h *sshSftpHandle, err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errSftpTooLarge) {
		return sftpErrTooLarge
	}
	if errors.Is(err, errSSHInvalidRequest) {
		return sshErrInvalidRequest
	}
	if errors.Is(err, errSSHSessionClosed) {
		return sshErrSessionClosed
	}
	if h != nil && h.isClosed() {
		return sshErrSessionClosed
	}
	if code, ok := classifySFTPErrorCode(err); ok {
		return code
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) {
		return sshErrSessionClosed
	}
	if errors.Is(err, context.Canceled) {
		return sshErrCancelled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return sshErrTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return sshErrTimeout
	}
	var openChErr *ssh.OpenChannelError
	if errors.As(err, &openChErr) {
		return sshErrChannelRejected
	}
	return sshErrInternalError
}

func classifySFTPTransferError(tx *sshSftpTransferJob, err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errSftpTooLarge) {
		return sftpErrTooLarge
	}
	if tx != nil && tx.cancelled.Load() {
		return sshErrCancelled
	}
	if tx != nil && tx.handle != nil && tx.handle.isClosed() {
		return sshErrSessionClosed
	}
	var localErr *sftpLocalIOError
	if errors.As(err, &localErr) {
		return sftpErrIOError
	}
	if code, ok := classifySFTPErrorCode(err); ok {
		return code
	}
	if errors.Is(err, context.Canceled) {
		return sshErrCancelled
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) {
		return sshErrSessionClosed
	}
	return sftpErrIOError
}

type sshSftpHandle struct {
	id         uint64
	sessID     uint64
	client     *sftp.Client
	ctx        context.Context
	cancel     context.CancelFunc
	unregister func()

	stopped      atomic.Bool
	abandonedOps atomic.Int32
	closeOnce    sync.Once

	mu        sync.Mutex
	closed    bool
	transfers map[uint64]*sshSftpTransferJob
}

func (h *sshSftpHandle) isClosed() bool {
	if h.stopped.Load() {
		return true
	}
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	return closed
}

// closeInternal unregisters h, cancels and aborts all in-flight transfers
// belonging to h, and closes only h.client. Safe to call multiple times.
func (h *sshSftpHandle) closeInternal() {
	h.closeOnce.Do(func() {
		var txs []*sshSftpTransferJob

		sftpMu.Lock()
		if sftpHandles[h.id] == h {
			delete(sftpHandles, h.id)
		}
		h.mu.Lock()
		h.closed = true
		if len(h.transfers) > 0 {
			txs = make([]*sshSftpTransferJob, 0, len(h.transfers))
			for tid, tx := range h.transfers {
				txs = append(txs, tx)
				delete(sftpTransfers, tid)
			}
			h.transfers = nil
		}
		h.mu.Unlock()
		sftpMu.Unlock()

		h.cancel()
		for _, tx := range txs {
			tx.cancel()
			go tx.abortActiveFiles()
		}
		if h.client != nil {
			_ = h.client.Close()
		}
	})
}

// closeAbandoned unregisters h and asynchronously closes ONLY h.client (never
// the parent terminal session's *ssh.Client) when repeated timed-out ops pile
// up on a dead/wedged SFTP subsystem.
func (h *sshSftpHandle) closeAbandoned() {
	h.stopped.Store(true)
	sftpMu.Lock()
	if sftpHandles[h.id] == h {
		delete(sftpHandles, h.id)
	}
	sftpMu.Unlock()
	if h.unregister != nil {
		h.unregister()
	}
	h.cancel()
	go h.closeInternal()
}

type sshSftpTransferJob struct {
	id         uint64
	handle     *sshSftpHandle
	req        sshSftpTransferRequest
	ctx        context.Context
	cancel     context.CancelFunc
	postString func(string) bool

	cancelled atomic.Bool

	remoteMu      sync.Mutex
	remoteFile    *sftp.File
	remoteAborted bool

	localMu      sync.Mutex
	localFile    *os.File
	localAborted bool
}

func (tx *sshSftpTransferJob) setRemoteFile(f *sftp.File) bool {
	tx.remoteMu.Lock()
	defer tx.remoteMu.Unlock()
	if tx.remoteAborted {
		_ = f.Close()
		return false
	}
	tx.remoteFile = f
	return true
}

func (tx *sshSftpTransferJob) setLocalFile(f *os.File) bool {
	tx.localMu.Lock()
	defer tx.localMu.Unlock()
	if tx.localAborted {
		_ = f.Close()
		return false
	}
	tx.localFile = f
	return true
}

// closeLocal closes tx.localFile at most once and blocks concurrent callers
// until the underlying os.File.Close has returned, so os.Remove(localPath)
// always runs after the descriptor is closed.
func (tx *sshSftpTransferJob) closeLocal() error {
	tx.localMu.Lock()
	defer tx.localMu.Unlock()
	tx.localAborted = true
	f := tx.localFile
	tx.localFile = nil
	if f == nil {
		return nil
	}
	return f.Close()
}

func (tx *sshSftpTransferJob) closeRemote() error {
	tx.remoteMu.Lock()
	defer tx.remoteMu.Unlock()
	tx.remoteAborted = true
	f := tx.remoteFile
	tx.remoteFile = nil
	if f == nil {
		return nil
	}
	return f.Close()
}

func (tx *sshSftpTransferJob) abortActiveFiles() {
	_ = tx.closeLocal()
	_ = tx.closeRemote()
}

// Global SFTP registries. Lock hierarchy (strict, never invert):
//
//	sftpMu -> h.mu
//
// Never acquire tx.mu, call sess.registerCleanup/unregister, perform I/O, or
// invoke postString while holding sftpMu or h.mu.
var (
	sftpMu          sync.Mutex
	sftpSeq         uint64
	sftpHandles     = map[uint64]*sshSftpHandle{}
	sftpTransferSeq uint64
	sftpTransfers   = map[uint64]*sshSftpTransferJob{}
)

func openSFTPClientWithTimeout(parentCtx context.Context, timeout time.Duration, client *ssh.Client) (*sftp.Client, error) {
	if timeout <= 0 {
		timeout = sftpDefaultOpenTimeout
	}
	openCtx, openCancel := context.WithTimeout(parentCtx, timeout)
	defer openCancel()

	// Capture sftpNewClient before spawning so test swaps in t.Cleanup never race.
	newClientFn := sftpNewClient
	sc, err := openWithAbandon(openCtx, func() (*sftp.Client, error) {
		return newClientFn(client)
	})
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, errSSHSessionClosed
		}
		return nil, err
	}
	return sc, nil
}

// openSFTPHandleForSession opens a fresh independent *sftp.Client channel on
// sess, registers it for automatic teardown when sess closes, and returns its
// non-zero sftp_id. Used both by mode="sftp" (via sshOnSftpModeReady) and by
// tunn_ssh_sftp_open.
func openSFTPHandleForSession(sess *sshSession) (uint64, error) {
	if sess == nil {
		return 0, errSSHSessionClosed
	}
	if sess.mode == sshModeProbe {
		return 0, fmt.Errorf("%w: probe session does not support sftp", errSSHInvalidRequest)
	}
	client, err := sess.liveClient()
	if err != nil {
		return 0, err
	}

	sc, err := openSFTPClientWithTimeout(sess.ctx, sshSftpOpenTimeout, client)
	if err != nil {
		return 0, err
	}

	sftpMu.Lock()
	sftpSeq++
	sftpID := sftpSeq
	sftpMu.Unlock()

	hCtx, hCancel := context.WithCancel(sess.ctx)
	h := &sshSftpHandle{
		id:        sftpID,
		sessID:    sess.id,
		client:    sc,
		ctx:       hCtx,
		cancel:    hCancel,
		transfers: make(map[uint64]*sshSftpTransferJob),
	}

	unregister, ok := sess.registerCleanup(func() {
		h.closeInternal()
	})
	if !ok {
		h.closeInternal()
		return 0, errSSHSessionClosed
	}
	h.unregister = unregister

	sftpMu.Lock()
	h.mu.Lock()
	alreadyClosed := h.closed
	if !alreadyClosed {
		sftpHandles[sftpID] = h
	}
	h.mu.Unlock()
	sftpMu.Unlock()

	if alreadyClosed {
		unregister()
		return 0, errSSHSessionClosed
	}
	return sftpID, nil
}

// sshSftpOpen opens an independent *sftp.Client channel on the live SSH
// session identified by sessID and returns {"sftp_id":K} or
// {"error":"...","code":"..."}.
func sshSftpOpen(sessID uint64) string {
	sess, _, err := lookupLiveSSHSession(sessID)
	if err != nil {
		return sshSftpErrorJSON(classifySSHError(err), err)
	}
	sftpID, err := openSFTPHandleForSession(sess)
	if err != nil {
		return sshSftpErrorJSON(classifySFTPOpError(nil, err), err)
	}
	return jsonString(sshSftpOpenReply{SftpID: sftpID})
}

// sshSftpClose unregisters sftpID, cancels all in-flight transfers belonging
// to sftpID, and closes only that *sftp.Client asynchronously. Idempotent and
// strictly non-blocking.
func sshSftpClose(sftpID uint64) {
	if sftpID == 0 {
		return
	}
	sftpMu.Lock()
	h := sftpHandles[sftpID]
	if h != nil {
		h.stopped.Store(true)
		delete(sftpHandles, sftpID)
	}
	sftpMu.Unlock()
	if h == nil {
		return
	}
	if h.unregister != nil {
		h.unregister()
	}
	h.cancel()
	go h.closeInternal()
}

func lookupLiveSFTPHandle(sftpID uint64) (*sshSftpHandle, error) {
	if sftpID == 0 {
		return nil, fmt.Errorf("%w: invalid sftp id", errSSHInvalidRequest)
	}
	sftpMu.Lock()
	h := sftpHandles[sftpID]
	sftpMu.Unlock()
	if h == nil || h.isClosed() {
		return nil, errSSHSessionClosed
	}
	return h, nil
}

func sftpEntryKind(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "symlink"
	case mode.IsDir():
		return "directory"
	case mode.IsRegular():
		return "file"
	default:
		return "other"
	}
}

func sftpIsWinSlash(c byte) bool {
	return c == '/' || c == '\\'
}

func sftpIsASCIILetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func sftpUpperDrive(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}

// sftpNormalizeDrivePath converts an explicit Windows drive path — native
// ("C:\Users\Alice\repo", "C:/Users/Alice/repo", "C:\", "C:") or leading-
// slash SFTP ("/C:/Users/Alice/repo", "/C:\", "/C:/", "/C:") — into canonical
// SFTP form ("/C:/Users/Alice/repo", or "/C:/" for a drive root). Non-drive
// paths (including POSIX paths like "/" or "/home/dev", UNC/device paths, and
// drive-relative "C:foo") return (p, false) unchanged.
func sftpNormalizeDrivePath(p string) (string, bool) {
	var (
		drive byte
		rest  string
	)
	switch {
	case len(p) >= 3 && p[0] == '/' && sftpIsASCIILetter(p[1]) && p[2] == ':':
		if len(p) > 3 && !sftpIsWinSlash(p[3]) {
			return p, false
		}
		drive = p[1]
		rest = p[3:]
	case len(p) >= 2 && sftpIsASCIILetter(p[0]) && p[1] == ':':
		if len(p) > 2 && !sftpIsWinSlash(p[2]) {
			return p, false
		}
		drive = p[0]
		rest = p[2:]
	default:
		return p, false
	}
	cleaned := posixpath.Clean("/" + strings.ReplaceAll(rest, "\\", "/"))
	return "/" + string(sftpUpperDrive(drive)) + ":" + cleaned, true
}

func sftpBaseName(p string) string {
	if p == "" {
		return ""
	}
	if norm, ok := sftpNormalizeDrivePath(p); ok {
		p = norm
	}
	trimmed := p
	for len(trimmed) > 1 && strings.HasSuffix(trimmed, "/") {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if trimmed == "/" {
		return "/"
	}
	if slash := strings.LastIndexByte(trimmed, '/'); slash >= 0 {
		return trimmed[slash+1:]
	}
	return trimmed
}

func sftpJoinPath(parent, name string) string {
	if norm, ok := sftpNormalizeDrivePath(parent); ok {
		parent = norm
	}
	if parent == "" || parent == "/" {
		return "/" + name
	}
	return strings.TrimRight(parent, "/") + "/" + name
}

func sftpEntryFromFileInfo(name, fullPath string, fi os.FileInfo) sshSftpEntry {
	entry := sshSftpEntry{
		Name: name,
		Path: fullPath,
		Kind: sftpEntryKind(fi.Mode()),
		Size: fi.Size(),
	}
	if mt := fi.ModTime(); !mt.IsZero() && mt.Unix() != 0 {
		ms := mt.UnixMilli()
		entry.ModifiedMs = &ms
	}
	if fs, ok := fi.Sys().(*sftp.FileStat); ok && fs != nil {
		if fs.Mode != 0 {
			perms := fs.Mode & 0xFFF
			entry.Permissions = &perms
		}
	} else {
		perms := uint32(fi.Mode().Perm())
		if fi.Mode()&os.ModeSetuid != 0 {
			perms |= 0o4000
		}
		if fi.Mode()&os.ModeSetgid != 0 {
			perms |= 0o2000
		}
		if fi.Mode()&os.ModeSticky != 0 {
			perms |= 0o1000
		}
		entry.Permissions = &perms
	}
	return entry
}

type sftpCancellableFile struct {
	mu     sync.Mutex
	file   *sftp.File
	closed bool
}

func (cf *sftpCancellableFile) set(f *sftp.File) bool {
	cf.mu.Lock()
	if cf.closed {
		cf.mu.Unlock()
		_ = f.Close()
		return false
	}
	cf.file = f
	cf.mu.Unlock()
	return true
}

func (cf *sftpCancellableFile) close() {
	cf.mu.Lock()
	cf.closed = true
	f := cf.file
	cf.file = nil
	cf.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// sshSftpOp executes one synchronous metadata or small-file operation on the
// live *sftp.Client identified by sftpID with a bounded timeout and immediate
// unblock on handle close. Intended to run on TunnFfiWorkerPool.
func sshSftpOp(sftpID uint64, opJSON string) string {
	trimmed := strings.TrimSpace(opJSON)
	if trimmed == "" {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp op: empty request"))
	}
	var req sshSftpOpRequest
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return sshSftpErrorJSON(sshErrInvalidRequest, fmt.Errorf("sftp op: parse request: %w", err))
	}
	if req.MaxBytes < 0 {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp op: max_bytes must be >= 0"))
	}
	if req.TimeoutMs < 0 {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp op: timeout_ms must be >= 0"))
	}

	// Validate op parameters before handle lookup only for clearly malformed ops,
	// or check handle first when request shape is valid.
	switch req.Op {
	case "list", "stat", "resolve", "read", "mkdir", "delete":
		if req.Path == "" {
			return sshSftpErrorJSON(sshErrInvalidRequest, fmt.Errorf("sftp %s: path is required", req.Op))
		}
	case "rename":
		if req.From == "" || req.To == "" {
			return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp rename: from and to are required"))
		}
	default:
		return sshSftpErrorJSON(sshErrInvalidRequest, fmt.Errorf("sftp op: unsupported op %q", req.Op))
	}

	h, err := lookupLiveSFTPHandle(sftpID)
	if err != nil {
		return sshSftpErrorJSON(classifySFTPOpError(nil, err), err)
	}
	if h.ctx.Err() != nil {
		return sshSftpErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}

	timeout := sshSftpOpDefaultTimeout
	if req.Op == "read" {
		timeout = sshSftpReadOpDefaultTimeout
	}
	if timeout <= 0 {
		if req.Op == "read" {
			timeout = sftpDefaultReadOpTimeout
		} else {
			timeout = sftpDefaultOpTimeout
		}
	}
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	maxAbandoned := sshSftpMaxAbandonedOps
	if maxAbandoned <= 0 {
		maxAbandoned = sftpMaxAbandonedOps
	}

	const (
		sftpOpRunning   int32 = 0
		sftpOpFinished  int32 = 1
		sftpOpAbandoned int32 = 2
	)

	opCtx, opCancel := context.WithCancel(h.ctx)
	done := make(chan string, 1)
	var opState atomic.Int32

	go func() {
		defer func() {
			if !opState.CompareAndSwap(sftpOpRunning, sftpOpFinished) {
				h.abandonedOps.Add(-1)
			}
		}()
		done <- executeSFTPOp(opCtx, h, req)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case reply := <-done:
		opCancel()
		return reply
	case <-h.ctx.Done():
		opCancel()
		return sshSftpErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	case <-timer.C:
		opCancel()
		if h.ctx.Err() != nil || h.isClosed() {
			return sshSftpErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
		}
		if opState.CompareAndSwap(sftpOpRunning, sftpOpAbandoned) {
			if int(h.abandonedOps.Add(1)) >= maxAbandoned {
				h.closeAbandoned()
			}
		}
		return sshSftpErrorJSON(sshErrTimeout, context.DeadlineExceeded)
	}
}

func executeSFTPOp(opCtx context.Context, h *sshSftpHandle, req sshSftpOpRequest) string {
	switch req.Op {
	case "list":
		infos, err := h.client.ReadDir(req.Path)
		if err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		entries := make([]sshSftpEntry, 0, len(infos))
		for _, fi := range infos {
			name := fi.Name()
			if name == "." || name == ".." {
				continue
			}
			entries = append(entries, sftpEntryFromFileInfo(name, sftpJoinPath(req.Path, name), fi))
		}
		sort.Slice(entries, func(i, j int) bool {
			iDir := entries[i].Kind == "directory"
			jDir := entries[j].Kind == "directory"
			if iDir != jDir {
				return iDir
			}
			li := strings.ToLower(entries[i].Name)
			lj := strings.ToLower(entries[j].Name)
			if li != lj {
				return li < lj
			}
			return entries[i].Name < entries[j].Name
		})
		return jsonString(sshSftpListReply{Entries: entries})

	case "stat":
		fi, err := h.client.Stat(req.Path)
		if err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		entry := sftpEntryFromFileInfo(sftpBaseName(req.Path), req.Path, fi)
		return jsonString(sshSftpStatReply{Entry: entry})

	case "resolve":
		resolved, err := h.client.RealPath(req.Path)
		if err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		return jsonString(sshSftpResolveReply{Path: resolved})

	case "read":
		return executeSFTPReadOp(opCtx, h, req)

	case "mkdir":
		if err := h.client.Mkdir(req.Path); err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		return jsonString(sshSftpOKReply{OK: true})

	case "rename":
		if err := h.client.Rename(req.From, req.To); err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		return jsonString(sshSftpOKReply{OK: true})

	case "delete":
		var derr error
		if req.IsDir {
			derr = h.client.RemoveDirectory(req.Path)
		} else {
			derr = h.client.Remove(req.Path)
		}
		if derr != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, derr), derr)
		}
		return jsonString(sshSftpOKReply{OK: true})

	default:
		return sshSftpErrorJSON(sshErrInvalidRequest, fmt.Errorf("sftp op: unsupported op %q", req.Op))
	}
}

func executeSFTPReadOp(opCtx context.Context, h *sshSftpHandle, req sshSftpOpRequest) string {
	if err := opCtx.Err(); err != nil {
		return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
	}

	var cf sftpCancellableFile
	stopClose := context.AfterFunc(opCtx, cf.close)
	defer stopClose()
	defer cf.close()

	f, err := h.client.Open(req.Path)
	if err != nil {
		return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
	}
	if !cf.set(f) {
		err := opCtx.Err()
		if err == nil {
			err = context.Canceled
		}
		return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
	}

	if req.MaxBytes > 0 {
		if err := opCtx.Err(); err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		if fi, serr := f.Stat(); serr == nil && fi.Size() > req.MaxBytes {
			return sshSftpErrorJSON(sftpErrTooLarge, &sftpTooLargeError{
				bytesRead: fi.Size(),
				maxBytes:  req.MaxBytes,
			})
		}
	}

	buf := make([]byte, sftpTransferChunkBytes)
	var out bytes.Buffer
	for {
		if err := opCtx.Err(); err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		chunk := buf
		if req.MaxBytes > 0 {
			rem := req.MaxBytes + 1 - int64(out.Len())
			if rem <= 0 {
				return sshSftpErrorJSON(sftpErrTooLarge, &sftpTooLargeError{
					bytesRead: int64(out.Len()),
					maxBytes:  req.MaxBytes,
				})
			}
			if rem < int64(len(chunk)) {
				chunk = chunk[:rem]
			}
		}
		n, rerr := f.Read(chunk)
		if n > 0 {
			if err := opCtx.Err(); err != nil {
				return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
			}
			out.Write(chunk[:n])
			if req.MaxBytes > 0 && int64(out.Len()) > req.MaxBytes {
				return sshSftpErrorJSON(sftpErrTooLarge, &sftpTooLargeError{
					bytesRead: int64(out.Len()),
					maxBytes:  req.MaxBytes,
				})
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if err := opCtx.Err(); err != nil {
				return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
			}
			return sshSftpErrorJSON(classifySFTPOpError(h, rerr), rerr)
		}
	}
	return jsonString(sshSftpReadReply{DataB64: base64.StdEncoding.EncodeToString(out.Bytes())})
}

// sshSftpTransfer validates reqJSON synchronously, registers a non-zero
// transfer_id under sftpID, spawns a background disk-streaming goroutine, and
// immediately returns {"transfer_id":M} or {"error":"...","code":"..."}.
func sshSftpTransfer(sftpID uint64, reqJSON string, postString func(string) bool) string {
	if sftpID == 0 {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp transfer: invalid sftp id"))
	}
	trimmed := strings.TrimSpace(reqJSON)
	if trimmed == "" {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp transfer: empty request"))
	}
	var req sshSftpTransferRequest
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return sshSftpErrorJSON(sshErrInvalidRequest, fmt.Errorf("sftp transfer: parse request: %w", err))
	}
	switch req.Op {
	case "download_to_file", "upload_from_file":
	default:
		return sshSftpErrorJSON(sshErrInvalidRequest, fmt.Errorf("sftp transfer: unsupported op %q", req.Op))
	}
	if req.RemotePath == "" {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp transfer: remote_path is required"))
	}
	if req.LocalPath == "" {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp transfer: local_path is required"))
	}
	if req.MaxBytes < 0 {
		return sshSftpErrorJSON(sshErrInvalidRequest, errors.New("sftp transfer: max_bytes must be >= 0"))
	}

	sftpMu.Lock()
	h := sftpHandles[sftpID]
	if h == nil || h.stopped.Load() {
		sftpMu.Unlock()
		return sshSftpErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		sftpMu.Unlock()
		return sshSftpErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}
	sftpTransferSeq++
	transferID := sftpTransferSeq
	txCtx, txCancel := context.WithCancel(h.ctx)
	tx := &sshSftpTransferJob{
		id:         transferID,
		handle:     h,
		req:        req,
		ctx:        txCtx,
		cancel:     txCancel,
		postString: postString,
	}
	if h.transfers == nil {
		h.transfers = make(map[uint64]*sshSftpTransferJob)
	}
	h.transfers[transferID] = tx
	sftpTransfers[transferID] = tx
	h.mu.Unlock()
	sftpMu.Unlock()

	go tx.run()
	return jsonString(sshSftpTransferReply{TransferID: transferID})
}

// sshSftpCancel unregisters and cancels the in-flight transfer identified by
// transferID, closing its active file handles asynchronously to unblock I/O
// promptly. Idempotent and strictly non-blocking.
func sshSftpCancel(transferID uint64) {
	if transferID == 0 {
		return
	}
	sftpMu.Lock()
	tx := sftpTransfers[transferID]
	if tx != nil {
		delete(sftpTransfers, transferID)
		if tx.handle != nil {
			tx.handle.mu.Lock()
			delete(tx.handle.transfers, transferID)
			tx.handle.mu.Unlock()
		}
	}
	sftpMu.Unlock()
	if tx == nil {
		return
	}
	tx.cancelled.Store(true)
	tx.cancel()
	go tx.abortActiveFiles()
}

func (tx *sshSftpTransferJob) unregister() {
	sftpMu.Lock()
	if sftpTransfers[tx.id] == tx {
		delete(sftpTransfers, tx.id)
	}
	if tx.handle != nil {
		tx.handle.mu.Lock()
		if tx.handle.transfers[tx.id] == tx {
			delete(tx.handle.transfers, tx.id)
		}
		tx.handle.mu.Unlock()
	}
	sftpMu.Unlock()
	tx.cancel()
}

func (tx *sshSftpTransferJob) run() {
	defer tx.unregister()

	var (
		written int64
		err     error
	)
	switch tx.req.Op {
	case "download_to_file":
		written, err = tx.runDownload()
	case "upload_from_file":
		written, err = tx.runUpload()
	default:
		err = fmt.Errorf("%w: unsupported transfer op %q", errSSHInvalidRequest, tx.req.Op)
	}

	if err == nil {
		if tx.postString != nil {
			tx.postString(sshSftpDoneEventJSON(written))
		}
		return
	}
	if errors.Is(err, errSSHConsumerClosed) {
		return
	}
	code := classifySFTPTransferError(tx, err)
	var (
		bytesRead int64
		maxBytes  int64
	)
	var tooLarge *sftpTooLargeError
	if errors.As(err, &tooLarge) {
		bytesRead = tooLarge.bytesRead
		maxBytes = tooLarge.maxBytes
	} else {
		bytesRead = written
		maxBytes = tx.req.MaxBytes
	}
	if tx.postString != nil {
		tx.postString(sshSftpTransferErrorEventJSON(code, err.Error(), bytesRead, maxBytes))
	}
}

type sftpProgressReporter struct {
	postString func(string) bool
	total      *int64
	lastBytes  int64
	lastAt     time.Time
	emitted    bool
}

func (p *sftpProgressReporter) emit(written int64, now time.Time) error {
	p.emitted, p.lastBytes, p.lastAt = true, written, now
	if p.postString != nil && !p.postString(sshSftpProgressEventJSON(written, p.total)) {
		return errSSHConsumerClosed
	}
	return nil
}

func (p *sftpProgressReporter) report(written int64) error {
	now := time.Now()
	if p.emitted && written-p.lastBytes < sftpProgressMinBytes && now.Sub(p.lastAt) < sftpProgressInterval {
		return nil
	}
	return p.emit(written, now)
}

func (p *sftpProgressReporter) flush(written int64) error {
	if p.emitted && p.lastBytes == written {
		return nil
	}
	return p.emit(written, time.Now())
}

func (tx *sshSftpTransferJob) runDownload() (int64, error) {
	if err := tx.ctx.Err(); err != nil {
		return 0, err
	}

	remoteFile, err := tx.handle.client.Open(tx.req.RemotePath)
	if err != nil {
		return 0, err
	}
	if !tx.setRemoteFile(remoteFile) {
		if tx.ctx.Err() != nil {
			return 0, tx.ctx.Err()
		}
		return 0, context.Canceled
	}

	var (
		createdLocal bool
		completed    bool
		written      int64
	)
	defer func() {
		_ = tx.closeLocal()
		_ = tx.closeRemote()
		if createdLocal && !completed {
			_ = os.Remove(tx.req.LocalPath)
		}
	}()

	if err := tx.ctx.Err(); err != nil {
		return 0, err
	}

	var total *int64
	if fi, serr := remoteFile.Stat(); serr == nil {
		sz := fi.Size()
		total = &sz
		if tx.req.MaxBytes > 0 && sz > tx.req.MaxBytes {
			return sz, &sftpTooLargeError{bytesRead: sz, maxBytes: tx.req.MaxBytes}
		}
	}

	if err := tx.ctx.Err(); err != nil {
		return 0, err
	}

	if dir := filepath.Dir(tx.req.LocalPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, &sftpLocalIOError{err: err}
		}
	}
	localFile, err := os.OpenFile(tx.req.LocalPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, &sftpLocalIOError{err: err}
	}
	createdLocal = true
	if !tx.setLocalFile(localFile) {
		if tx.ctx.Err() != nil {
			return 0, tx.ctx.Err()
		}
		return 0, context.Canceled
	}

	buf := make([]byte, sftpTransferChunkBytes)
	progress := sftpProgressReporter{postString: tx.postString, total: total}

	for {
		if err := tx.ctx.Err(); err != nil {
			return written, err
		}
		n, rerr := remoteFile.Read(buf)
		if n > 0 {
			if err := tx.ctx.Err(); err != nil {
				return written, err
			}
			nextWritten := written + int64(n)
			if tx.req.MaxBytes > 0 && nextWritten > tx.req.MaxBytes {
				return nextWritten, &sftpTooLargeError{
					bytesRead: nextWritten,
					maxBytes:  tx.req.MaxBytes,
				}
			}
			if _, werr := localFile.Write(buf[:n]); werr != nil {
				if tx.ctx.Err() != nil {
					return written, tx.ctx.Err()
				}
				return written, &sftpLocalIOError{err: werr}
			}
			written = nextWritten
			if err := progress.report(written); err != nil {
				return written, err
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if tx.ctx.Err() != nil {
				return written, tx.ctx.Err()
			}
			return written, rerr
		}
	}

	if err := tx.ctx.Err(); err != nil {
		return written, err
	}
	if err := tx.closeLocal(); err != nil {
		if tx.ctx.Err() != nil {
			return written, tx.ctx.Err()
		}
		return written, &sftpLocalIOError{err: err}
	}
	if err := tx.closeRemote(); err != nil {
		if tx.ctx.Err() != nil {
			return written, tx.ctx.Err()
		}
		return written, err
	}
	completed = true

	return written, progress.flush(written)
}

func (tx *sshSftpTransferJob) runUpload() (int64, error) {
	if err := tx.ctx.Err(); err != nil {
		return 0, err
	}

	localFile, err := os.Open(tx.req.LocalPath)
	if err != nil {
		return 0, &sftpLocalIOError{err: err}
	}
	if !tx.setLocalFile(localFile) {
		if tx.ctx.Err() != nil {
			return 0, tx.ctx.Err()
		}
		return 0, context.Canceled
	}

	var (
		written int64
	)
	defer func() {
		_ = tx.closeRemote()
		_ = tx.closeLocal()
	}()

	var total *int64
	if fi, serr := localFile.Stat(); serr == nil {
		sz := fi.Size()
		total = &sz
	}

	if err := tx.ctx.Err(); err != nil {
		return 0, err
	}

	remoteFile, err := tx.handle.client.OpenFile(tx.req.RemotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		if tx.ctx.Err() != nil {
			return 0, tx.ctx.Err()
		}
		return 0, err
	}
	if !tx.setRemoteFile(remoteFile) {
		if tx.ctx.Err() != nil {
			return 0, tx.ctx.Err()
		}
		return 0, context.Canceled
	}

	buf := make([]byte, sftpTransferChunkBytes)
	progress := sftpProgressReporter{postString: tx.postString, total: total}

	for {
		if err := tx.ctx.Err(); err != nil {
			return written, err
		}
		n, rerr := localFile.Read(buf)
		if n > 0 {
			if err := tx.ctx.Err(); err != nil {
				return written, err
			}
			nw, werr := remoteFile.Write(buf[:n])
			if nw > 0 {
				written += int64(nw)
			}
			if werr != nil {
				if tx.ctx.Err() != nil {
					return written, tx.ctx.Err()
				}
				return written, werr
			}
			if err := progress.report(written); err != nil {
				return written, err
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if tx.ctx.Err() != nil {
				return written, tx.ctx.Err()
			}
			return written, &sftpLocalIOError{err: rerr}
		}
	}

	if err := tx.ctx.Err(); err != nil {
		return written, err
	}
	if err := tx.closeRemote(); err != nil {
		if tx.ctx.Err() != nil {
			return written, tx.ctx.Err()
		}
		return written, err
	}
	if err := tx.closeLocal(); err != nil {
		if tx.ctx.Err() != nil {
			return written, tx.ctx.Err()
		}
		return written, &sftpLocalIOError{err: err}
	}

	return written, progress.flush(written)
}
