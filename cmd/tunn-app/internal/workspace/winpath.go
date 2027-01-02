package workspace

import (
	"errors"
	"path"
	"strings"
)

var (
	errDisallowedWinPath = errors.New("permission denied: UNC and device paths are not allowed")
	errInvalidWinPath    = errors.New("permission denied: invalid Windows path")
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

// normalizeWindowsSFTPPath validates and normalizes an incoming Windows path
// (either SFTP-style "/C:/..." or native "C:/..."), rejecting UNC and Win32/NT
// device namespaces.
func normalizeWindowsSFTPPath(home, raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errInvalidWinPath
	}
	if len(raw) >= 2 && isWinSlash(raw[0]) && isWinSlash(raw[1]) {
		return "", errDisallowedWinPath
	}
	if len(raw) >= 3 && isWinSlash(raw[0]) && raw[1] == '?' && raw[2] == '?' && (len(raw) == 3 || isWinSlash(raw[3])) {
		return "", errDisallowedWinPath
	}
	if len(raw) >= 3 && isWinSlash(raw[0]) && isASCIILetter(raw[1]) && raw[2] == ':' {
		if len(raw) > 3 && !isWinSlash(raw[3]) {
			return "", errInvalidWinPath
		}
		return formatWinDrivePath(raw[1], raw[3:]), nil
	}
	if len(raw) >= 2 && isASCIILetter(raw[0]) && raw[1] == ':' {
		if len(raw) > 2 && !isWinSlash(raw[2]) {
			return "", errInvalidWinPath
		}
		return formatWinDrivePath(raw[0], raw[2:]), nil
	}
	if len(raw) >= 1 && isWinSlash(raw[0]) {
		return path.Clean(strings.ReplaceAll(raw, "\\", "/")), nil
	}
	rel := strings.ReplaceAll(raw, "\\", "/")
	if drive, homeRest, ok := parseWinDrivePath(home); ok {
		joined := homeRest
		if rel != "" && rel != "." {
			joined = path.Join(homeRest, rel)
		}
		return formatWinDrivePath(drive, joined), nil
	}
	if rel == "" || rel == "." {
		if home != "" {
			return path.Clean(strings.ReplaceAll(home, "\\", "/")), nil
		}
		return ".", nil
	}
	return path.Clean(rel), nil
}
