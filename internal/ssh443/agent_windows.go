//go:build windows

package ssh443

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsDefaultAgentPipe = `\\.\pipe\openssh-ssh-agent`

// windowsPipeBusyTimeout bounds how long dialSSHAgent retries ERROR_PIPE_BUSY
// on a Windows named pipe when ctx carries no tighter deadline.
var windowsPipeBusyTimeout = 2 * time.Second

// windowsPipeWaitSlice bounds each WaitNamedPipeW call so ctx cancellation is
// checked promptly while waiting for a busy pipe instance.
const windowsPipeWaitSlice = 50 * time.Millisecond

var (
	kernel32DLL       = windows.NewLazySystemDLL("kernel32.dll")
	procWaitNamedPipe = kernel32DLL.NewProc("WaitNamedPipeW")
)

func waitNamedPipe(pathPtr *uint16, timeoutMs uint32) error {
	r1, _, e1 := procWaitNamedPipe.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(timeoutMs),
	)
	if r1 != 0 {
		return nil
	}
	if e1 != nil && e1 != windows.ERROR_SUCCESS {
		return e1
	}
	return windows.ERROR_SEM_TIMEOUT
}

func dialWindowsNamedPipe(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pipePath := strings.ReplaceAll(addr, "/", `\`)
	pathPtr, err := windows.UTF16PtrFromString(pipePath)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: pipePath, Err: err}
	}

	deadline := time.Now().Add(windowsPipeBusyTimeout)
	ctxBounded := false
	if dl, ok := ctx.Deadline(); ok && !dl.After(deadline) {
		deadline = dl
		ctxBounded = true
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := windows.CreateFile(
			pathPtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED,
			0,
		)
		if err == nil {
			return os.NewFile(uintptr(h), pipePath), nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, &os.PathError{Op: "open", Path: pipePath, Err: err}
		}

		rem := time.Until(deadline)
		if rem <= 0 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// time.Until(deadline) can reach <= 0 slightly before Go's
			// context timer goroutine populates ctx.Err().
			if ctxBounded {
				return nil, context.DeadlineExceeded
			}
			return nil, &os.PathError{Op: "open", Path: pipePath, Err: windows.ERROR_PIPE_BUSY}
		}
		wait := rem
		if wait > windowsPipeWaitSlice {
			wait = windowsPipeWaitSlice
		}
		waitMs := uint32(wait / time.Millisecond)
		if waitMs == 0 {
			waitMs = 1
		}
		werr := waitNamedPipe(pathPtr, waitMs)
		if werr != nil && !errors.Is(werr, windows.ERROR_SEM_TIMEOUT) && !errors.Is(werr, windows.ERROR_PIPE_BUSY) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &os.PathError{Op: "open", Path: pipePath, Err: werr}
		}
	}
}

func dialSSHAgent(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	if isWindowsNamedPipe(addr) {
		return dialWindowsNamedPipe(ctx, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

func defaultSSHAgentAddr() string { return windowsDefaultAgentPipe }
