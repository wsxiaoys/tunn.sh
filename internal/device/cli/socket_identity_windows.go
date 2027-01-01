//go:build windows

package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"tunn.sh/internal/env"
	"tunn.sh/internal/winacl"
)

// socketIdentity captures an eager, handle-based file identity snapshot on
// Windows. Using GetFileInformationByHandle avoids os.SameFile's lazy path
// re-open (which is fooled by delete+recreate at the same path for AF_UNIX
// regular files on Windows 10 1903+). The 64-bit file index's high bits carry
// the NTFS sequence number, so an immediately reused MFT record still yields a
// distinct identity; CreationTime is carried as an additional identity field.
type socketIdentity struct {
	vol     uint32
	idx     uint64
	created uint64
}

func statSocketIdentity(path string) (socketIdentity, error) {
	namep, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return socketIdentity{}, &os.PathError{Op: "UTF16PtrFromString", Path: path, Err: err}
	}
	h, err := syscall.CreateFile(
		namep,
		0,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return socketIdentity{}, &os.PathError{Op: "CreateFile", Path: path, Err: err}
	}
	defer syscall.CloseHandle(h)

	ft, err := syscall.GetFileType(h)
	if err != nil {
		return socketIdentity{}, &os.PathError{Op: "GetFileType", Path: path, Err: err}
	}
	if ft != syscall.FILE_TYPE_DISK {
		return socketIdentity{}, &os.PathError{
			Op:   "GetFileType",
			Path: path,
			Err:  fmt.Errorf("unexpected file type %#x", ft),
		}
	}

	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return socketIdentity{}, &os.PathError{Op: "GetFileInformationByHandle", Path: path, Err: err}
	}

	id := socketIdentity{
		vol:     info.VolumeSerialNumber,
		idx:     uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		created: uint64(info.CreationTime.HighDateTime)<<32 | uint64(info.CreationTime.LowDateTime),
	}
	if !id.valid() {
		return socketIdentity{}, &os.PathError{
			Op:   "GetFileInformationByHandle",
			Path: path,
			Err:  errors.New("zero file identity"),
		}
	}
	return id, nil
}

func (id socketIdentity) valid() bool {
	return id.vol != 0 || id.idx != 0 || id.created != 0
}

func (id socketIdentity) same(other socketIdentity) bool {
	if !id.valid() || !other.valid() {
		return false
	}
	return id.vol == other.vol && id.idx == other.idx && id.created == other.created
}

func (id socketIdentity) String() string {
	if !id.valid() {
		return "none"
	}
	return fmt.Sprintf("vol=0x%x idx=0x%x created=0x%x", id.vol, id.idx, id.created)
}

// listenAndPlaceSignalSocket binds the Unix socket at sock on Windows.
// Windows AF_UNIX does not support atomic rename over an existing socket file,
// and statSocketIdentity uses GetFileInformationByHandle (volume + 64-bit NTFS
// file index with MFT sequence number + creation time), so delete+recreate
// already produces a distinct identity.
func listenAndPlaceSignalSocket(sock string) (net.Listener, error) {
	if err := env.CheckUnixSocketPath(sock, "TUNN_RUNTIME"); err != nil {
		return nil, err
	}
	if err := winacl.MkdirAllOwnerOnly(filepath.Dir(sock), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sock)
		return nil, err
	}
	if err := winacl.RestrictFileToOwner(sock); err != nil && !errors.Is(err, winacl.ErrACLUnsupported) {
		_ = ln.Close()
		_ = os.Remove(sock)
		return nil, err
	}
	return ln, nil
}
