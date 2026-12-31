// Package expose tracks active public expose routes, validates room-scoped
// hostnames, maintains cross-edge Redis leases, and tears down routes when a
// room member is revoked or restricted.
package expose

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/store"
)

const (
	// MaxLabelLen is the RFC 1035/1123 maximum length of a single DNS label.
	MaxLabelLen = naming.MaxDNSLabelLen
	// HostSuffixLen is the length of the lowercase base32 HMAC suffix (40 bits).
	HostSuffixLen = 8
	// MaxNameLen is the maximum length of a route name so "<name>-<hmac8>"
	// fits within MaxLabelLen (63 - 1 - 8 = 54).
	MaxNameLen = MaxLabelLen - 1 - HostSuffixLen
)

var hostSuffixEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Sentinel errors returned by Registry operations and hostname validation.
var (
	ErrMissingHostKey = errors.New("expose: host key is required")
	ErrInvalidName    = errors.New("expose: invalid bind name (must be 1..54 chars of lowercase a-z, 0-9, -, no leading/trailing -)")
	ErrInvalidRoomID  = errors.New("expose: invalid room ID")
	ErrInvalidMember  = errors.New("expose: member key is required")
	ErrConflict       = errors.New("expose: hostname is already registered")
	ErrClosed         = errors.New("expose: registry is closed")
)

// ConflictError is returned when Register fails because another member already
// holds the route name. It unwraps to ErrConflict so errors.Is(err, ErrConflict)
// continues to match.
type ConflictError struct {
	HostLabel string
	Name      string
	MemberKey string
}

func (e *ConflictError) Error() string {
	if e == nil {
		return ErrConflict.Error()
	}
	if e.Name != "" {
		return fmt.Sprintf("expose: route %q is already registered", e.Name)
	}
	return ErrConflict.Error()
}

func (e *ConflictError) Unwrap() error { return ErrConflict }

// NormalizeDomain normalizes a configured public expose domain: trims
// surrounding whitespace, lowercases it, and strips leading and trailing dots.
func NormalizeDomain(raw string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(raw)), ".")
}

// ValidateName normalizes a required bind name to lowercase and checks that it
// is a valid DNS label of 1..MaxNameLen (54) chars ([a-z0-9-], no leading or
// trailing -).
func ValidateName(name string) (string, error) {
	norm := strings.ToLower(name)
	if len(norm) > MaxNameLen || !naming.ValidDNSLabel(norm) {
		return "", fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return norm, nil
}

// NormalizeHostLabel normalizes a full host label to lowercase and verifies it
// is a valid single DNS label (1..63 chars of [a-z0-9-], no leading/trailing -).
func NormalizeHostLabel(label string) (string, error) {
	norm := strings.ToLower(label)
	if !naming.ValidDNSLabel(norm) {
		return "", fmt.Errorf("%w: %q", ErrInvalidName, label)
	}
	return norm, nil
}

// BuildHostLabel constructs and validates the server-keyed single-level host
// label "<name>-<hmac8>" for an expose bind, where <hmac8> is the first 40 bits
// (5 bytes) of HMAC-SHA256(hostKey, normRoomID + "\x00" + normName) encoded as
// 8 lowercase RFC 4648 base32 characters (a-z, 2-7).
//
// Fails closed with ErrMissingHostKey when hostKey is empty, ErrInvalidRoomID
// when roomID is not a valid DNS label, and ErrInvalidName when name is empty,
// invalid, or longer than MaxNameLen (54) characters.
func BuildHostLabel(hostKey []byte, roomID, name string) (string, error) {
	if len(hostKey) == 0 {
		return "", ErrMissingHostKey
	}
	normRoom := strings.ToLower(roomID)
	if !naming.ValidDNSLabel(normRoom) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRoomID, roomID)
	}
	normName, err := ValidateName(name)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, hostKey)
	_, _ = mac.Write([]byte(normRoom))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(normName))
	var sum [sha256.Size]byte
	mac.Sum(sum[:0])
	suffix := hostSuffixEncoding.EncodeToString(sum[:5])
	return normName + "-" + suffix, nil
}

// ExtractName extracts the route name from a full host label of the form
// "<name>-<8-char-base32-hmac>". Returns ("", false) when hostLabel is not a
// well-formed expose host label.
func ExtractName(hostLabel string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(hostLabel))
	if len(norm) < 1+1+HostSuffixLen || len(norm) > MaxLabelLen {
		return "", false
	}
	sep := len(norm) - 1 - HostSuffixLen
	if norm[sep] != '-' {
		return "", false
	}
	suffix := norm[sep+1:]
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if !((c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return "", false
		}
	}
	name, err := ValidateName(norm[:sep])
	if err != nil {
		return "", false
	}
	return name, true
}

// MemberAllowed reports whether a room lookup result authorizes exposing routes
// in roomID: the key must belong to roomID as a device or an unrestricted node.
func MemberAllowed(res store.LookupResult, ok bool, roomID string) bool {
	if !ok || !strings.EqualFold(res.Room.ID, roomID) {
		return false
	}
	return res.Device != nil || (res.Node != nil && !res.Node.Restricted)
}
