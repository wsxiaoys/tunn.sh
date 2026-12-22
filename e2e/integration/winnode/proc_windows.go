//go:build windows

package winnode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	logonWithProfile         = 0x00000001
	createUnicodeEnvironment = 0x00000400
	createNoWindow           = 0x08000000
	winStillActive           = 259
)

var (
	advapi32                    = windows.NewLazySystemDLL("advapi32.dll")
	procCreateProcessWithLogonW = advapi32.NewProc("CreateProcessWithLogonW")
)

type userCred struct {
	User   string
	Domain string
	Pass   string
}

type userProc struct {
	pid     int
	procH   windows.Handle
	outPath string
	errPath string
	closed  bool
}

func (p *userProc) Pid() int { return p.pid }

func (p *userProc) Output() string {
	var b strings.Builder
	if raw, err := os.ReadFile(p.outPath); err == nil {
		b.Write(raw)
	}
	if p.errPath != "" && p.errPath != p.outPath {
		if raw, err := os.ReadFile(p.errPath); err == nil {
			b.Write(raw)
		}
	}
	return b.String()
}

func (p *userProc) Stdout() string {
	raw, _ := os.ReadFile(p.outPath)
	return string(raw)
}

func (p *userProc) Stderr() string {
	if p.errPath == "" {
		return ""
	}
	raw, _ := os.ReadFile(p.errPath)
	return string(raw)
}

func (p *userProc) Kill() error {
	if p.closed || p.procH == 0 {
		return nil
	}
	return windows.TerminateProcess(p.procH, 1)
}

func (p *userProc) Wait(ctx context.Context) (int, error) {
	if p.closed || p.procH == 0 {
		return 0, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := windows.WaitForSingleObject(p.procH, windows.INFINITE)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			p.Close()
			return -1, err
		}
	case <-ctx.Done():
		_ = p.Kill()
		<-done
		p.Close()
		return -1, ctx.Err()
	}
	var code uint32
	err := windows.GetExitCodeProcess(p.procH, &code)
	p.Close()
	if err != nil {
		return -1, err
	}
	return int(code), nil
}

func (p *userProc) Close() {
	if p.closed {
		return
	}
	p.closed = true
	if p.procH != 0 {
		_ = windows.CloseHandle(p.procH)
		p.procH = 0
	}
}

// startAsUser launches exe with args strictly under cred's Windows user token
// via CreateProcessWithLogonW (LOGON_WITH_PROFILE). stdout and stderr are
// redirected to files in logDir (which must be writable by cred.User).
func startAsUser(cred userCred, exe string, args []string, workDir string, env []string, logDir, tag string) (*userProc, error) {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir logDir: %w", err)
	}
	ts := time.Now().UnixNano()
	outPath := filepath.Join(logDir, fmt.Sprintf("%s-%d.out.log", tag, ts))
	errPath := filepath.Join(logDir, fmt.Sprintf("%s-%d.err.log", tag, ts))

	nulH, err := openInheritableFile("NUL", windows.GENERIC_READ, windows.OPEN_EXISTING)
	if err != nil {
		return nil, fmt.Errorf("open NUL: %w", err)
	}
	defer windows.CloseHandle(nulH)

	outH, err := openInheritableFile(outPath, windows.GENERIC_WRITE, windows.CREATE_ALWAYS)
	if err != nil {
		return nil, fmt.Errorf("open stdout file %s: %w", outPath, err)
	}
	defer windows.CloseHandle(outH)

	errH, err := openInheritableFile(errPath, windows.GENERIC_WRITE, windows.CREATE_ALWAYS)
	if err != nil {
		return nil, fmt.Errorf("open stderr file %s: %w", errPath, err)
	}
	defer windows.CloseHandle(errH)

	userPtr, err := windows.UTF16PtrFromString(cred.User)
	if err != nil {
		return nil, err
	}
	var domainPtr *uint16
	if cred.Domain != "" {
		domainPtr, err = windows.UTF16PtrFromString(cred.Domain)
		if err != nil {
			return nil, err
		}
	}
	passPtr, err := windows.UTF16PtrFromString(cred.Pass)
	if err != nil {
		return nil, err
	}
	appPtr, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return nil, err
	}
	cmdBuf, err := windows.UTF16FromString(buildWinCmdLine(exe, args))
	if err != nil {
		return nil, err
	}
	var dirPtr *uint16
	if workDir != "" {
		dirPtr, err = windows.UTF16PtrFromString(workDir)
		if err != nil {
			return nil, err
		}
	}
	envBlock := buildEnvBlock(env)
	var envPtr uintptr
	if len(envBlock) > 0 {
		envPtr = uintptr(unsafe.Pointer(&envBlock[0]))
	}

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput = nulH
	si.StdOutput = outH
	si.StdErr = errH

	var pi windows.ProcessInformation
	flags := uint32(createUnicodeEnvironment | createNoWindow)
	r1, _, callErr := procCreateProcessWithLogonW.Call(
		uintptr(unsafe.Pointer(userPtr)),
		uintptr(unsafe.Pointer(domainPtr)),
		uintptr(unsafe.Pointer(passPtr)),
		uintptr(logonWithProfile),
		uintptr(unsafe.Pointer(appPtr)),
		uintptr(unsafe.Pointer(&cmdBuf[0])),
		uintptr(flags),
		envPtr,
		uintptr(unsafe.Pointer(dirPtr)),
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	runtime.KeepAlive(envBlock)
	if r1 == 0 {
		return nil, fmt.Errorf("CreateProcessWithLogonW(%s, %q): %w", cred.User, exe, callErr)
	}
	_ = windows.CloseHandle(pi.Thread)
	return &userProc{
		pid:     int(pi.ProcessId),
		procH:   pi.Process,
		outPath: outPath,
		errPath: errPath,
	}, nil
}

func runAsUser(ctx context.Context, cred userCred, exe string, args []string, workDir string, env []string, logDir, tag string) (stdout, stderr string, code int, err error) {
	p, err := startAsUser(cred, exe, args, workDir, env, logDir, tag)
	if err != nil {
		return "", "", -1, err
	}
	code, err = p.Wait(ctx)
	return p.Stdout(), p.Stderr(), code, err
}

func openInheritableFile(path string, access, disp uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	return windows.CreateFile(p, access, share, &sa, disp, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

func buildWinCmdLine(exe string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, syscall.EscapeArg(exe))
	for _, a := range args {
		parts = append(parts, syscall.EscapeArg(a))
	}
	return strings.Join(parts, " ")
}

func buildEnvBlock(env []string) []uint16 {
	if len(env) == 0 {
		return []uint16{0, 0}
	}
	// Deduplicate by case-insensitive key (last wins) and sort as required by
	// CreateProcessWithLogonW with CREATE_UNICODE_ENVIRONMENT.
	m := make(map[string]string, len(env))
	origKey := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		lk := strings.ToUpper(k)
		m[lk] = v
		origKey[lk] = k
	}
	keys := make([]string, 0, len(m))
	for lk := range m {
		keys = append(keys, lk)
	}
	sort.Strings(keys)

	var block []uint16
	for _, lk := range keys {
		entry := origKey[lk] + "=" + m[lk]
		u, err := windows.UTF16FromString(entry)
		if err != nil {
			continue
		}
		block = append(block, u...) // includes trailing NUL
	}
	block = append(block, 0)
	return block
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == winStillActive
}

func isCurrentProcessElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
