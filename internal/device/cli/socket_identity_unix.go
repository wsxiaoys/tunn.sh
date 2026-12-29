//go:build unix

package cli

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"tunn.sh/internal/env"
)

// socketIdentity captures an eager file-identity snapshot for a bound Unix
// socket path so teardown can verify the path still refers to the same inode.
type socketIdentity struct {
	info os.FileInfo
}

func statSocketIdentity(path string) (socketIdentity, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return socketIdentity{}, err
	}
	return socketIdentity{info: fi}, nil
}

func (id socketIdentity) valid() bool {
	return id.info != nil
}

func (id socketIdentity) same(other socketIdentity) bool {
	if !id.valid() || !other.valid() {
		return false
	}
	return os.SameFile(id.info, other.info) && id.info.ModTime().Equal(other.info.ModTime())
}

func (id socketIdentity) String() string {
	if !id.valid() {
		return "none"
	}
	if st, ok := id.info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("dev=%#x ino=%#x", uint64(st.Dev), uint64(st.Ino))
	}
	return fmt.Sprintf("name=%q", id.info.Name())
}

// listenAndPlaceSignalSocket binds a fresh Unix socket at a short temporary
// sibling path, restricts its permissions to 0o600, and atomically renames it
// onto sock. Keeping the previous sock entry linked until rename prevents the
// kernel from immediately recycling the same (dev, ino) onto the replacement
// socket (which would fool os.SameFile identity checks and allow a retiring
// proxy's cleanup to unlink the live replacement socket), eliminates any
// transient ENOENT gap during takeover, and closes the post-bind chmod window.
func listenAndPlaceSignalSocket(sock string) (net.Listener, error) {
	if err := env.CheckUnixSocketPath(sock, "TUNN_RUNTIME"); err != nil {
		return nil, err
	}
	var rnd [5]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	tmpSock := filepath.Join(filepath.Dir(sock), ".s-"+hex.EncodeToString(rnd[:]))
	ln, err := net.Listen("unix", tmpSock)
	if err != nil {
		return nil, err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(tmpSock, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(tmpSock)
		return nil, err
	}
	if err := os.Rename(tmpSock, sock); err != nil {
		_ = ln.Close()
		_ = os.Remove(tmpSock)
		return nil, err
	}
	return ln, nil
}
