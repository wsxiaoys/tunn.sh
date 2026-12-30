// Go SFTP subsystem for cmd/libtunn built on top of sshapi.go's *ssh.Client
// session registry using github.com/pkg/sftp.
//
// Kept out of export.go (no import "C") so independent sftp_id lifecycles,
// metadata/small-file ops, disk-streaming transfers, max_bytes enforcement,
// cancellation, and partial-file cleanup can be unit- and integration-tested
// directly under `go test -race` and CGO_ENABLED=0.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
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

	// sftpTransferChunkBytes bounds in-memory chunk size for disk-streaming
	// download_to_file / upload_from_file transfers.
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

// sftpNewClient constructs an *sftp.Client over an existing *ssh.Client; tests
// can swap it to inject stalled or failing channel opens.
var sftpNewClient = func(c *ssh.Client) (*sftp.Client, error) {
	return sftp.NewClient(c)
}

func init() {
	sshOnSftpModeReady = openSFTPHandleForSession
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
	Op       string `json:"op"`
	Path     string `json:"path,omitempty"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
	IsDir    bool   `json:"is_dir,omitempty"`
	MaxBytes int64  `json:"max_bytes,omitempty"`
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

	stopped   atomic.Bool
	closeOnce sync.Once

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

	// Unbuffered result channel + abandonment guard ensures a late sftp.NewClient
	// return after timeout or session cancellation is always closed instead of
	// leaking an orphaned SFTP subsystem channel.
	type openRes struct {
		sc  *sftp.Client
		err error
	}
	openCh := make(chan openRes)
	openAbandoned := make(chan struct{})
	newClientFn := sftpNewClient
	go func() {
		sc, err := newClientFn(client)
		if err != nil {
			select {
			case openCh <- openRes{err: err}:
			case <-openAbandoned:
			}
			return
		}
		select {
		case openCh <- openRes{sc: sc}:
		case <-openAbandoned:
			_ = sc.Close()
		}
	}()

	select {
	case res := <-openCh:
		if res.err != nil {
			return nil, res.err
		}
		return res.sc, nil
	case <-openCtx.Done():
		close(openAbandoned)
		if parentCtx.Err() != nil {
			return nil, errSSHSessionClosed
		}
		return nil, openCtx.Err()
	}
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

func sftpBaseName(p string) string {
	if p == "" {
		return ""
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

// sshSftpOp executes one synchronous metadata or small-file operation on the
// live *sftp.Client identified by sftpID. Intended to run on TunnFfiWorkerPool.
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
		f, err := h.client.Open(req.Path)
		if err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		defer func() { _ = f.Close() }()

		if req.MaxBytes > 0 {
			if fi, serr := f.Stat(); serr == nil && fi.Size() > req.MaxBytes {
				return sshSftpErrorJSON(sftpErrTooLarge, &sftpTooLargeError{
					bytesRead: fi.Size(),
					maxBytes:  req.MaxBytes,
				})
			}
			data, err := io.ReadAll(io.LimitReader(f, req.MaxBytes+1))
			if err != nil {
				return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
			}
			if int64(len(data)) > req.MaxBytes {
				return sshSftpErrorJSON(sftpErrTooLarge, &sftpTooLargeError{
					bytesRead: int64(len(data)),
					maxBytes:  req.MaxBytes,
				})
			}
			return jsonString(sshSftpReadReply{DataB64: base64.StdEncoding.EncodeToString(data)})
		}

		data, err := io.ReadAll(f)
		if err != nil {
			return sshSftpErrorJSON(classifySFTPOpError(h, err), err)
		}
		return jsonString(sshSftpReadReply{DataB64: base64.StdEncoding.EncodeToString(data)})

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
	var (
		lastProgressBytes int64
		lastProgressAt    time.Time
		emittedProgress   bool
	)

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
			now := time.Now()
			if !emittedProgress ||
				written-lastProgressBytes >= sftpProgressMinBytes ||
				now.Sub(lastProgressAt) >= sftpProgressInterval {
				emittedProgress = true
				lastProgressBytes = written
				lastProgressAt = now
				if tx.postString != nil && !tx.postString(sshSftpProgressEventJSON(written, total)) {
					return written, errSSHConsumerClosed
				}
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

	if !emittedProgress || lastProgressBytes != written {
		if tx.postString != nil && !tx.postString(sshSftpProgressEventJSON(written, total)) {
			return written, errSSHConsumerClosed
		}
	}
	return written, nil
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
	var (
		lastProgressBytes int64
		lastProgressAt    time.Time
		emittedProgress   bool
	)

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
			now := time.Now()
			if !emittedProgress ||
				written-lastProgressBytes >= sftpProgressMinBytes ||
				now.Sub(lastProgressAt) >= sftpProgressInterval {
				emittedProgress = true
				lastProgressBytes = written
				lastProgressAt = now
				if tx.postString != nil && !tx.postString(sshSftpProgressEventJSON(written, total)) {
					return written, errSSHConsumerClosed
				}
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

	if !emittedProgress || lastProgressBytes != written {
		if tx.postString != nil && !tx.postString(sshSftpProgressEventJSON(written, total)) {
			return written, errSSHConsumerClosed
		}
	}
	return written, nil
}
