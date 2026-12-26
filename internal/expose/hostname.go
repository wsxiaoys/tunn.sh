// Package expose tracks active public expose routes, validates room-scoped
// hostnames, maintains cross-edge Redis leases, and tears down routes when a
// room member is revoked or restricted.
package expose

import (
	"errors"
	"fmt"
	"strings"

	"tunn.sh/internal/store"
)

// MaxLabelLen is the RFC 1035/1123 maximum length of a single DNS label.
const MaxLabelLen = 63

// Sentinel errors returned by Registry operations and hostname validation.
var (
	ErrInvalidName   = errors.New("expose: invalid bind name (must be lowercase a-z, 0-9, -, no leading/trailing -, total label <= 63 chars)")
	ErrInvalidRoomID = errors.New("expose: invalid room ID")
	ErrInvalidMember = errors.New("expose: member key is required")
	ErrConflict      = errors.New("expose: hostname is already registered")
	ErrClosed        = errors.New("expose: registry is closed")
)

// isDNSLabel reports whether s is a non-empty lowercase ASCII DNS label of at
// most MaxLabelLen bytes: [a-z0-9] with optional interior -.
func isDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > MaxLabelLen {
		return false
	}
	if s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// ValidateName normalizes a non-empty bind name to lowercase and checks that
// it is a valid DNS label (1..63 chars of [a-z0-9-], no leading or trailing -).
func ValidateName(name string) (string, error) {
	norm := strings.ToLower(name)
	if !isDNSLabel(norm) {
		return "", fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return norm, nil
}

// NormalizeHostLabel normalizes a full host label to lowercase and verifies it
// is a valid single DNS label (1..63 chars of [a-z0-9-], no leading/trailing -).
func NormalizeHostLabel(label string) (string, error) {
	norm := strings.ToLower(label)
	if !isDNSLabel(norm) {
		return "", fmt.Errorf("%w: %q", ErrInvalidName, label)
	}
	return norm, nil
}

// BuildHostLabel constructs and validates the room-scoped single-level host
// label for an expose bind:
//   - empty name: "<room-id>"
//   - named bind: "<name>-<room-id>"
//
// Both inputs are normalized to lowercase ASCII. Returns ErrInvalidRoomID when
// roomID is not a valid DNS label, and ErrInvalidName when name is invalid or
// the resulting label exceeds MaxLabelLen (63) characters.
func BuildHostLabel(roomID, name string) (string, error) {
	normRoom := strings.ToLower(roomID)
	if !isDNSLabel(normRoom) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRoomID, roomID)
	}
	if name == "" {
		return normRoom, nil
	}
	normName, err := ValidateName(name)
	if err != nil {
		return "", err
	}
	label := normName + "-" + normRoom
	if len(label) > MaxLabelLen {
		return "", fmt.Errorf("%w: %q exceeds %d characters (%d)", ErrInvalidName, label, MaxLabelLen, len(label))
	}
	return label, nil
}

// MemberAllowed reports whether a room lookup result authorizes exposing routes
// in roomID: the key must belong to roomID as a device or an unrestricted node.
func MemberAllowed(res store.LookupResult, ok bool, roomID string) bool {
	if !ok || !strings.EqualFold(res.Room.ID, roomID) {
		return false
	}
	return res.Device != nil || (res.Node != nil && !res.Node.Restricted)
}
