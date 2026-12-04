package node

import (
	"encoding/base64"
	"io"
	"strings"
	"sync"
)

// OSC 7501 is the agent-status escape sequence: a program announces what it is
// doing (and whether it needs a human) without any harness hook. The form is
//
//	ESC ] 7501 ; key=value:key=value ( BEL | ESC \ )
//
// with colon-separated pairs:
//
//   - state (required): idle | working | done | blocked | error, or clear to
//     drop records. A report with an unrecognized state is ignored whole.
//   - id (optional): a slash path addressing one record; "" is the root.
//   - kind (optional): permission | question | auth, honored only for blocked.
//   - msg (optional): standard base64 of a UTF-8 one-line message.
//
// oscSniffer is a streaming, non-destructive tap over a terminal's output
// bytes: Write sees every chunk the node forwards to the client (the bytes
// pass through unchanged, and nothing is buffered or delayed), and Status
// reports the highest-priority record still active. It is safe for concurrent
// use, since the copy loop writes while a state query reads.
type oscSniffer struct {
	mu   sync.Mutex
	recs map[string]AgentStatus

	// onChange, when set, is called after an OSC 7501 sequence updates recs
	// with the new highest-priority Status() (called outside mu).
	onChange func(*AgentStatus)

	// Parser state. Only Write advances it, but mu guards it too so the
	// struct stays simple to reason about.
	state int
	code  []byte
	buf   []byte
}

// Parser states.
const (
	oscGround     = iota // between escapes
	oscEsc               // saw ESC
	oscCommand           // inside ESC ] <number>, before ';'
	oscPayload           // inside ESC ] 7501 ; <payload>
	oscPayloadEsc        // saw ESC inside the payload (maybe the ST terminator)
	oscSkip              // inside an OSC we do not care about
	oscSkipEsc           // saw ESC inside an ignored OSC
)

// Bounds keep a hostile or buggy stream from growing node memory.
const (
	oscMaxCode     = 8    // ESC ] <digits> is short; longer is not ours
	oscMaxPayload  = 4096 // one OSC 7501 payload
	oscMaxRecords  = 256  // distinct ids tracked per stream
	oscMaxMsgBytes = 2048 // decoded msg
	oscMaxMsgRunes = 200  // msg after decoding, as the contract caps it
)

// State precedence, highest last: idle < done < working < error < blocked.
var stateRank = map[string]int{
	"idle": 0, "done": 1, "working": 2, "error": 3, "blocked": 4,
}

func newOscSniffer() *oscSniffer { return &oscSniffer{} }

// Write taps one chunk of terminal output. Callers pass the bytes they are
// about to forward to the client; the sniffer never mutates or reorders them.
func (s *oscSniffer) Write(p []byte) {
	var events []*AgentStatus
	var cb func(*AgentStatus)
	s.mu.Lock()
	cb = s.onChange
	for _, b := range p {
		if changed := s.feed(b); changed && cb != nil {
			events = append(events, s.statusLocked())
		}
	}
	s.mu.Unlock()
	for _, st := range events {
		cb(st)
	}
}

// Status is the highest-priority record still active, or nil when none is.
// Ties break by id so the answer is stable across calls.
func (s *oscSniffer) Status() *AgentStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *oscSniffer) statusLocked() *AgentStatus {
	var best *AgentStatus
	bestID := ""
	for id, rec := range s.recs {
		if best == nil || stateRank[rec.State] > stateRank[best.State] ||
			(stateRank[rec.State] == stateRank[best.State] && id < bestID) {
			v := rec
			best, bestID = &v, id
		}
	}
	return best
}

// Clear drops every record (a fresh session, or a terminal that reset).
func (s *oscSniffer) Clear() {
	s.mu.Lock()
	s.recs = nil
	s.mu.Unlock()
}

// feed advances the byte-level state machine by one byte and reports whether
// a complete OSC 7501 sequence updated recs.
func (s *oscSniffer) feed(b byte) bool {
	switch s.state {
	case oscGround:
		if b == 0x1b {
			s.state = oscEsc
		}
	case oscEsc:
		switch b {
		case ']':
			s.state = oscCommand
			s.code = s.code[:0]
		case 0x1b: // stay; a repeated ESC is still one escape
		default:
			s.state = oscGround
		}
	case oscCommand:
		switch {
		case b == ';':
			if string(s.code) == "7501" {
				s.state = oscPayload
				s.buf = s.buf[:0]
			} else {
				s.state = oscSkip
			}
		case b == 0x07: // BEL ends a non-7501 OSC with no payload
			s.state = oscGround
		case b == 0x1b:
			s.state = oscEsc
		case len(s.code) >= oscMaxCode:
			s.state = oscSkip
		default:
			s.code = append(s.code, b)
		}
	case oscPayload:
		switch {
		case b == 0x07: // BEL
			changed := s.finish(s.buf)
			s.state = oscGround
			return changed
		case b == 0x1b:
			s.state = oscPayloadEsc
		case len(s.buf) >= oscMaxPayload:
			s.state = oscSkip
		default:
			s.buf = append(s.buf, b)
		}
	case oscPayloadEsc:
		switch b {
		case '\\': // ST
			changed := s.finish(s.buf)
			s.state = oscGround
			return changed
		case 0x1b: // stay; awaiting the final byte
		default:
			// Not a terminator: the escape was payload after all. Keep it and
			// resume collecting, unless we are already at the cap.
			if len(s.buf)+1 < oscMaxPayload {
				s.buf = append(s.buf, 0x1b, b)
				s.state = oscPayload
			} else {
				s.state = oscSkip
			}
		}
	case oscSkip:
		switch b {
		case 0x07:
			s.state = oscGround
		case 0x1b:
			s.state = oscSkipEsc
		}
	case oscSkipEsc:
		switch b {
		case '\\':
			s.state = oscGround
		case 0x1b:
		default:
			s.state = oscSkip
		}
	}
	return false
}

// finish applies one complete OSC 7501 payload and reports whether recs was
// updated.
func (s *oscSniffer) finish(payload []byte) bool {
	var state, id, kind, msg string
	haveState := false
	for _, pair := range strings.Split(string(payload), ":") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		switch k {
		case "state":
			state, haveState = v, true
		case "id":
			id = v
		case "kind":
			kind = v
		case "msg":
			msg = decodeOscMsg(v)
		}
	}
	if !haveState {
		return false
	}
	if state == "clear" {
		s.clearLocked(id)
		return true
	}
	st, ok := newAgentStatus(state, kind, msg)
	if !ok {
		return false
	}
	if s.recs == nil {
		s.recs = make(map[string]AgentStatus)
	}
	if _, known := s.recs[id]; !known && len(s.recs) >= oscMaxRecords {
		return false
	}
	s.recs[id] = st
	return true
}

// clearLocked drops the addressed id and its descendants (id/*), or every
// record when id is empty.
func (s *oscSniffer) clearLocked(id string) {
	if len(s.recs) == 0 {
		return
	}
	if id == "" {
		s.recs = nil
		return
	}
	delete(s.recs, id)
	prefix := id + "/"
	for k := range s.recs {
		if strings.HasPrefix(k, prefix) {
			delete(s.recs, k)
		}
	}
}

// newAgentStatus builds a validated AgentStatus: the state must be one of the
// five the contract names, and kind is honored only for blocked.
func newAgentStatus(state, kind, msg string) (AgentStatus, bool) {
	if _, ok := stateRank[state]; !ok {
		return AgentStatus{}, false
	}
	st := AgentStatus{State: state, Msg: clampMsg(msg)}
	if state == "blocked" {
		switch kind {
		case "permission", "question", "auth":
			st.Kind = kind
		}
	}
	return st, true
}

// decodeOscMsg decodes a standard base64 msg into its one-line text. Invalid
// base64, or a payload over the byte cap, reads as no message.
func decodeOscMsg(v string) string {
	if v == "" {
		return ""
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(v)
	}
	if err != nil || len(b) > oscMaxMsgBytes {
		return ""
	}
	return clampMsg(string(b))
}

// clampMsg makes a status message one line and caps it at oscMaxMsgRunes runes.
func clampMsg(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > oscMaxMsgRunes {
		s = strings.TrimSpace(string(r[:oscMaxMsgRunes]))
	}
	return s
}

// higherStatus is the one of a and b with the higher state precedence (blocked
// > error > working > done > idle), nil-safe.
func higherStatus(a, b *AgentStatus) *AgentStatus {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case stateRank[b.State] > stateRank[a.State]:
		return b
	}
	return a
}

// rollupStatus folds many statuses into one by state precedence. nil when none
// is present.
func rollupStatus(list ...*AgentStatus) *AgentStatus {
	var best *AgentStatus
	for _, st := range list {
		best = higherStatus(best, st)
	}
	return best
}

// tapReader runs a sniffer over every byte read from r, handing the same bytes
// back untouched to the caller. It is how the node's PTY copy loop taps a
// plain shell's output without changing it.
type tapReader struct {
	r io.Reader
	s *oscSniffer
}

func (t tapReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.s.Write(p[:n])
	}
	return n, err
}
