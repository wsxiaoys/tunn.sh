package exitroute

import (
	"fmt"
	"strconv"
	"strings"
)

// Action is the routing decision for a dial target.
type Action uint8

const (
	ActionDirect Action = iota
	ActionExit
	ActionNode
)

// String returns a human-readable name for the action.
func (a Action) String() string {
	switch a {
	case ActionDirect:
		return "direct"
	case ActionExit:
		return "exit"
	case ActionNode:
		return "node"
	default:
		return fmt.Sprintf("action(%d)", a)
	}
}

// Mode determines how region-matched targets are handled relative to the exit.
type Mode uint8

const (
	ModeAll Mode = iota
	ModeBypass
	ModeOnly
)

// String returns a human-readable name for the mode.
func (m Mode) String() string {
	switch m {
	case ModeAll:
		return "all"
	case ModeBypass:
		return "bypass"
	case ModeOnly:
		return "only"
	default:
		return fmt.Sprintf("mode(%d)", m)
	}
}

// Policy configures how a Router splits traffic between direct and exit paths.
type Policy struct {
	Mode Mode
	Code uint16
}

// ParsePolicy parses a policy string:
//   - "" or "all" (case-insensitive, surrounding whitespace ignored) -> ModeAll
//   - "bypass:<code>" or "only:<code>" where <code> is a non-zero uint16
//     in decimal (e.g. "86") or hex (e.g. "0x56").
func ParsePolicy(raw string) (Policy, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "all") {
		return Policy{Mode: ModeAll}, nil
	}
	modeStr, codeStr, ok := strings.Cut(s, ":")
	if !ok {
		return Policy{}, fmt.Errorf("exitroute: invalid policy %q", raw)
	}
	var mode Mode
	switch {
	case strings.EqualFold(modeStr, "bypass"):
		mode = ModeBypass
	case strings.EqualFold(modeStr, "only"):
		mode = ModeOnly
	default:
		return Policy{}, fmt.Errorf("exitroute: unknown mode in policy %q", raw)
	}
	v, err := strconv.ParseUint(codeStr, 0, 16)
	if err != nil || v == 0 {
		return Policy{}, fmt.Errorf("exitroute: invalid region code in policy %q", raw)
	}
	return Policy{Mode: mode, Code: uint16(v)}, nil
}

// String formats the policy canonically: "" for ModeAll, or
// "bypass:<decimal>" / "only:<decimal>".
func (p Policy) String() string {
	switch p.Mode {
	case ModeAll:
		return ""
	case ModeBypass:
		return "bypass:" + strconv.FormatUint(uint64(p.Code), 10)
	case ModeOnly:
		return "only:" + strconv.FormatUint(uint64(p.Code), 10)
	default:
		return ""
	}
}
