package node

import (
	"encoding/binary"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
)

const (
	sftpFXPOpen     = 3
	sftpFXPLstat    = 7
	sftpFXPSetstat  = 9
	sftpFXPOpendir  = 11
	sftpFXPRemove   = 13
	sftpFXPMkdir    = 14
	sftpFXPRmdir    = 15
	sftpFXPRealpath = 16
	sftpFXPStat     = 17
	sftpFXPRename   = 18
	sftpFXPReadlink = 19
	sftpFXPSymlink  = 20
	sftpFXPStatus   = 101
	sftpFXPExtended = 200

	sftpFXPermissionDenied = 3

	// Matches github.com/pkg/sftp maxMsgLength (256 KiB).
	maxWinSFTPPathPacket = 256 * 1024
)

var (
	errDisallowedWinSFTPPath = errors.New("permission denied: UNC and device paths are not allowed")
	errInvalidWinSFTPPath    = errors.New("permission denied: invalid Windows path")
)

func isWinSlash(c byte) bool {
	return c == '/' || c == '\\'
}

func isASCIILetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func upperDrive(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}

// formatWinDrivePath formats a Windows drive path as a canonical SFTP POSIX
// drive path ("/C:/..." or "/C:/" for a drive root), cleaning ".." so parent
// traversal clamps at the drive root just like Win32.
func formatWinDrivePath(drive byte, rest string) string {
	drive = upperDrive(drive)
	rest = strings.ReplaceAll(rest, "\\", "/")
	cleaned := path.Clean("/" + rest)
	return "/" + string(drive) + ":" + cleaned
}

// parseWinDrivePath parses a Windows home/base directory path in either native
// ("C:\Users\Alice", "C:/Users/Alice") or leading-slash SFTP ("/C:/Users/Alice")
// form into its uppercase drive letter and slash-cleaned path component.
func parseWinDrivePath(s string) (drive byte, rest string, ok bool) {
	if len(s) >= 3 && isWinSlash(s[0]) && isASCIILetter(s[1]) && s[2] == ':' {
		if len(s) > 3 && !isWinSlash(s[3]) {
			return 0, "", false
		}
		return upperDrive(s[1]), path.Clean("/" + strings.ReplaceAll(s[3:], "\\", "/")), true
	}
	if len(s) >= 2 && isASCIILetter(s[0]) && s[1] == ':' {
		if len(s) > 2 && !isWinSlash(s[2]) {
			return 0, "", false
		}
		return upperDrive(s[0]), path.Clean("/" + strings.ReplaceAll(s[2:], "\\", "/")), true
	}
	return 0, "", false
}

// isReservedWinDeviceName reports whether a single cleaned path segment matches
// a Win32 reserved DOS device name (CON, PRN, AUX, NUL, COM1-COM9, LPT1-LPT9,
// CONIN$, CONOUT$), mirroring Win32 RtlIsDosDeviceName_U rules (case-insensitive,
// ignoring extensions after the first '.' and trailing spaces/dots).
func isReservedWinDeviceName(seg string) bool {
	stem := seg
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " .")
	if len(stem) < 3 || len(stem) > 7 {
		return false
	}
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// validateWinSFTPSubpath rejects NTFS Alternate Data Streams (':'), illegal
// '?' characters, and Win32 reserved DOS device path segments.
func validateWinSFTPSubpath(subpath string) error {
	if strings.ContainsAny(subpath, ":?") {
		return errDisallowedWinSFTPPath
	}
	for _, seg := range strings.Split(subpath, "/") {
		if seg == "" {
			continue
		}
		if isReservedWinDeviceName(seg) {
			return errDisallowedWinSFTPPath
		}
	}
	return nil
}

func isDisallowedCleanedRootPath(cleaned string) bool {
	return strings.HasPrefix(cleaned, "//") ||
		cleaned == "/??" || strings.HasPrefix(cleaned, "/??/") ||
		cleaned == "/?" || strings.HasPrefix(cleaned, "/?/") ||
		cleaned == "/." || strings.HasPrefix(cleaned, "/./")
}

// normalizeWindowsSFTPPath validates and normalizes an incoming SFTP path for
// pkg/sftp on Windows before pkg/sftp applies its POSIX-only base-dir joining:
//
//   - UNC paths (\\server\share, //server/share, /\\..., /\..., \/...) and
//     Win32/NT device namespace paths (\\?\..., \\.\..., //?/..., //./...,
//     \??\..., /??/..., including traversal-obfuscated forms like /./??/UNC/...
//     or /a/../??/pipe/...) are explicitly rejected to prevent outbound
//     SMB/NTLM credential leaks or device/pipe namespace access.
//   - Win32 reserved DOS device segments (CON, PRN, AUX, NUL, COM1-COM9,
//     LPT1-LPT9, CONIN$, CONOUT$) and NTFS Alternate Data Streams (':' after
//     the drive letter) are rejected.
//   - Absolute drive paths (C:/..., C:\..., /C:/..., /C:\..., C:, /C:) are
//     canonicalized to /C:/... so pkg/sftp treats them as absolute rather than
//     prepending the server working directory.
//   - Single-leading-slash root-relative paths ("/", "/Windows/...") are
//     cleaned before validation and resolved against home's drive letter when
//     home is a Windows drive path.
//   - Relative paths (including "" and ".") are resolved against home.
func normalizeWindowsSFTPPath(home, raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errInvalidWinSFTPPath
	}

	// Reject any two-leading-slash prefix (\\, //, /\, \/) up front so neither
	// UNC shares nor Win32 device namespaces (\\?\, \\.\, //?/, //./) can pass.
	if len(raw) >= 2 && isWinSlash(raw[0]) && isWinSlash(raw[1]) {
		return "", errDisallowedWinSFTPPath
	}

	// '?' is illegal in Win32 filenames and is used by NT/Win32 object manager
	// prefixes (\??\, /??/, \\?\, /./??/...). Reject up front regardless of
	// traversal obfuscation.
	if strings.ContainsRune(raw, '?') {
		return "", errDisallowedWinSFTPPath
	}

	// Leading-slash Windows drive path (e.g. Win32-OpenSSH sftp.exe "/C:/...").
	if len(raw) >= 3 && isWinSlash(raw[0]) && isASCIILetter(raw[1]) && raw[2] == ':' {
		if len(raw) > 3 && !isWinSlash(raw[3]) {
			return "", errInvalidWinSFTPPath
		}
		rest := raw[3:]
		if strings.ContainsRune(rest, ':') {
			return "", errDisallowedWinSFTPPath
		}
		cleaned := path.Clean("/" + strings.ReplaceAll(rest, "\\", "/"))
		if err := validateWinSFTPSubpath(cleaned); err != nil {
			return "", err
		}
		return formatWinDrivePath(raw[1], cleaned), nil
	}

	// Native Windows drive path ("C:/...", "C:\...", or bare "C:").
	if len(raw) >= 2 && isASCIILetter(raw[0]) && raw[1] == ':' {
		if len(raw) > 2 && !isWinSlash(raw[2]) {
			return "", errInvalidWinSFTPPath
		}
		rest := raw[2:]
		if strings.ContainsRune(rest, ':') {
			return "", errDisallowedWinSFTPPath
		}
		cleaned := path.Clean("/" + strings.ReplaceAll(rest, "\\", "/"))
		if err := validateWinSFTPSubpath(cleaned); err != nil {
			return "", err
		}
		return formatWinDrivePath(raw[0], cleaned), nil
	}

	// Reject ':' anywhere in non-drive paths (blocks NTFS ADS like "file:ads",
	// "/dir/file:ads", and traversal-obfuscated drive syntax like "/./C:/...").
	if strings.ContainsRune(raw, ':') {
		return "", errDisallowedWinSFTPPath
	}

	// Single-leading-slash root-relative path ("/", "/foo/bar", "\foo\bar").
	// Clean before prefix checks and resolve against home's drive letter when
	// available so \??\... can never reach pkg/sftp's toLocalPath and "/" stays
	// consistent with home's drive.
	if len(raw) >= 1 && isWinSlash(raw[0]) {
		cleaned := path.Clean(strings.ReplaceAll(raw, "\\", "/"))
		if isDisallowedCleanedRootPath(cleaned) {
			return "", errDisallowedWinSFTPPath
		}
		if err := validateWinSFTPSubpath(cleaned); err != nil {
			return "", err
		}
		if drive, _, ok := parseWinDrivePath(home); ok {
			return formatWinDrivePath(drive, cleaned), nil
		}
		return cleaned, nil
	}

	// Relative path: resolve against home when home is a Windows drive path.
	rel := strings.ReplaceAll(raw, "\\", "/")
	if drive, homeRest, ok := parseWinDrivePath(home); ok {
		joined := homeRest
		if rel != "" && rel != "." {
			joined = path.Join(homeRest, rel)
		}
		cleaned := path.Clean("/" + joined)
		if err := validateWinSFTPSubpath(cleaned); err != nil {
			return "", err
		}
		return formatWinDrivePath(drive, cleaned), nil
	}
	if rel == "" {
		return ".", nil
	}
	cleaned := path.Clean(rel)
	if err := validateWinSFTPSubpath(cleaned); err != nil {
		return "", err
	}
	return cleaned, nil
}

// winSFTPConn wraps an SFTP server stream on Windows to normalize drive-letter
// paths and reject UNC/device paths before pkg/sftp processes client packets.
// Bulk data packets (READ, WRITE, READDIR, CLOSE, etc.) stream straight through
// without buffering the payload.
type winSFTPConn struct {
	rw   io.ReadWriteCloser
	home string

	// Read-side state (owned by sftp.Server.Serve reader goroutine).
	pending        []byte
	passthroughRem int64

	// Write-side state: pkg/sftp sendPacket writes header and payload in two
	// Write calls. Buffering partial packets ensures synthetic SSH_FXP_STATUS
	// rejections written from Read never interleave mid-packet.
	writeMu   sync.Mutex
	writeBuf  []byte
	writeNeed int
}

func newWinSFTPConn(rw io.ReadWriteCloser, home string) *winSFTPConn {
	return &winSFTPConn{rw: rw, home: home}
}

func (w *winSFTPConn) Close() error {
	return w.rw.Close()
}

func (w *winSFTPConn) Read(p []byte) (int, error) {
	for {
		if len(w.pending) > 0 {
			n := copy(p, w.pending)
			w.pending = w.pending[n:]
			if len(w.pending) == 0 {
				w.pending = nil
			}
			return n, nil
		}
		if w.passthroughRem > 0 {
			dst := p
			if int64(len(dst)) > w.passthroughRem {
				dst = dst[:w.passthroughRem]
			}
			n, err := w.rw.Read(dst)
			w.passthroughRem -= int64(n)
			return n, err
		}

		var hdr [5]byte
		if _, err := io.ReadFull(w.rw, hdr[:4]); err != nil {
			return 0, err
		}
		pktLen := binary.BigEndian.Uint32(hdr[:4])
		if pktLen == 0 {
			w.pending = append([]byte(nil), hdr[:4]...)
			continue
		}
		if _, err := io.ReadFull(w.rw, hdr[4:5]); err != nil {
			return 0, err
		}
		pktType := hdr[4]
		bodyLen := int64(pktLen) - 1

		if !isWinSFTPPathPacket(pktType) || bodyLen > maxWinSFTPPathPacket {
			w.pending = append([]byte(nil), hdr[:5]...)
			w.passthroughRem = bodyLen
			continue
		}

		body := make([]byte, bodyLen)
		if _, err := io.ReadFull(w.rw, body); err != nil {
			return 0, err
		}

		rewritten, rejectID, rejectErr := w.rewritePacketBody(pktType, body)
		if rejectErr != nil {
			if err := w.writeStatus(rejectID, sftpFXPermissionDenied, rejectErr.Error()); err != nil {
				return 0, err
			}
			continue
		}

		outLen := uint32(1 + len(rewritten))
		frame := make([]byte, 5+len(rewritten))
		binary.BigEndian.PutUint32(frame[:4], outLen)
		frame[4] = pktType
		copy(frame[5:], rewritten)
		w.pending = frame
	}
}

func (w *winSFTPConn) Write(p []byte) (int, error) {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	origLen := len(p)
	for len(p) > 0 {
		if len(w.writeBuf) == 0 && len(p) >= 4 {
			pktLen := binary.BigEndian.Uint32(p[:4])
			total := uint64(4) + uint64(pktLen)
			if total <= uint64(len(p)) {
				if err := writeAll(w.rw, p[:total]); err != nil {
					return 0, err
				}
				p = p[total:]
				continue
			}
		}

		if w.writeNeed == 0 {
			needHdr := 4 - len(w.writeBuf)
			take := min(len(p), needHdr)
			w.writeBuf = append(w.writeBuf, p[:take]...)
			p = p[take:]
			if len(w.writeBuf) < 4 {
				return origLen, nil
			}
			pktLen := binary.BigEndian.Uint32(w.writeBuf[:4])
			// Guard against absurd/corrupt packet sizes from ever allocating wildly.
			if uint64(pktLen) > 16*1024*1024 {
				if err := writeAll(w.rw, w.writeBuf); err != nil {
					w.writeBuf = w.writeBuf[:0]
					return 0, err
				}
				w.writeBuf = w.writeBuf[:0]
				if len(p) > 0 {
					if err := writeAll(w.rw, p); err != nil {
						return 0, err
					}
					p = nil
				}
				return origLen, nil
			}
			w.writeNeed = 4 + int(pktLen)
		}

		rem := w.writeNeed - len(w.writeBuf)
		take := min(len(p), rem)
		w.writeBuf = append(w.writeBuf, p[:take]...)
		p = p[take:]

		if len(w.writeBuf) == w.writeNeed {
			err := writeAll(w.rw, w.writeBuf)
			w.writeBuf = w.writeBuf[:0]
			w.writeNeed = 0
			if err != nil {
				return 0, err
			}
		}
	}
	return origLen, nil
}

func (w *winSFTPConn) writeStatus(id, code uint32, msg string) error {
	// SSH_FXP_STATUS: [len:4][type:1][id:4][code:4][msg:string][lang:string]
	payloadLen := 1 + 4 + 4 + 4 + len(msg) + 4
	pkt := make([]byte, 4+payloadLen)
	binary.BigEndian.PutUint32(pkt[0:4], uint32(payloadLen))
	pkt[4] = sftpFXPStatus
	binary.BigEndian.PutUint32(pkt[5:9], id)
	binary.BigEndian.PutUint32(pkt[9:13], code)
	binary.BigEndian.PutUint32(pkt[13:17], uint32(len(msg)))
	copy(pkt[17:17+len(msg)], msg)
	// trailing lang tag length is already 0

	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return writeAll(w.rw, pkt)
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func isWinSFTPPathPacket(typ byte) bool {
	switch typ {
	case sftpFXPOpen,
		sftpFXPLstat,
		sftpFXPSetstat,
		sftpFXPOpendir,
		sftpFXPRemove,
		sftpFXPMkdir,
		sftpFXPRmdir,
		sftpFXPRealpath,
		sftpFXPStat,
		sftpFXPRename,
		sftpFXPReadlink,
		sftpFXPSymlink,
		sftpFXPExtended:
		return true
	default:
		return false
	}
}

func decodeSFTPString(b []byte) (s string, rest []byte, ok bool) {
	if len(b) < 4 {
		return "", nil, false
	}
	n := binary.BigEndian.Uint32(b[:4])
	if uint64(n) > uint64(len(b)-4) {
		return "", nil, false
	}
	return string(b[4 : 4+n]), b[4+n:], true
}

func appendSFTPString(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func (w *winSFTPConn) rewritePacketBody(pktType byte, body []byte) (out []byte, rejectID uint32, rejectErr error) {
	if len(body) < 4 {
		return body, 0, nil
	}
	id := binary.BigEndian.Uint32(body[:4])
	rest := body[4:]

	rewriteN := func(prefix []byte, tail []byte, count int) ([]byte, uint32, error) {
		buf := make([]byte, 0, len(body)+64)
		buf = append(buf, prefix...)
		cur := tail
		for range count {
			raw, next, ok := decodeSFTPString(cur)
			if !ok {
				return body, 0, nil
			}
			norm, err := normalizeWindowsSFTPPath(w.home, raw)
			if err != nil {
				return nil, id, err
			}
			buf = appendSFTPString(buf, norm)
			cur = next
		}
		buf = append(buf, cur...)
		if 1+len(buf) > maxWinSFTPPathPacket {
			return nil, id, errInvalidWinSFTPPath
		}
		return buf, 0, nil
	}

	switch pktType {
	case sftpFXPOpen,
		sftpFXPLstat,
		sftpFXPSetstat,
		sftpFXPOpendir,
		sftpFXPRemove,
		sftpFXPMkdir,
		sftpFXPRmdir,
		sftpFXPRealpath,
		sftpFXPStat,
		sftpFXPReadlink:
		return rewriteN(body[:4], rest, 1)

	case sftpFXPRename, sftpFXPSymlink:
		return rewriteN(body[:4], rest, 2)

	case sftpFXPExtended:
		extName, afterExt, ok := decodeSFTPString(rest)
		if !ok {
			return body, 0, nil
		}
		prefixLen := len(body) - len(afterExt)
		switch extName {
		case "statvfs@openssh.com":
			return rewriteN(body[:prefixLen], afterExt, 1)
		case "posix-rename@openssh.com", "hardlink@openssh.com":
			return rewriteN(body[:prefixLen], afterExt, 2)
		default:
			return body, 0, nil
		}
	default:
		return body, 0, nil
	}
}
