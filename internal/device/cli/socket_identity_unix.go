//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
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
