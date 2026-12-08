package main

import "os"

// win32OpenSSHFDStateEnv is the private variable Win32-OpenSSH's posix_spawn
// emulation sets on a child it starts (a ProxyCommand such as `tunn dial`): it
// encodes the child's stdio fd types for the child's own POSIX-compat layer.
// Its value describes the *outer* ssh.exe's handles — for a ProxyCommand,
// overlapped named pipes — and Win32-OpenSSH reads it in any ssh.exe that
// inherits it (contrib/win32/win32compat/w32fd.c fd_table_initialize, which
// carries a TODO for exactly this grandparent case).
const win32OpenSSHFDStateEnv = "c28fc6f98a2c44abbbd89d6a3037d0d9_POSIX_FD_STATE"

// dropWin32OpenSSHFDState removes the inherited Win32-OpenSSH fd state from
// this process's environment, so no ssh.exe tunn starts (the `ssh -W` relay
// fallback, the `tunn _signal` proxy's upstream `ssh signal`) inherits it.
// Left in place, that grandchild ssh.exe treats tunn's synchronous anonymous
// stdio pipes as overlapped pipes, its stdio I/O blocks its event loop, and
// the cold `ssh <node>.tunn` dial hangs. tunn is not a Win32-OpenSSH binary,
// so the variable never describes tunn's own handles; elsewhere it is absent.
func dropWin32OpenSSHFDState() {
	_ = os.Unsetenv(win32OpenSSHFDStateEnv)
}
