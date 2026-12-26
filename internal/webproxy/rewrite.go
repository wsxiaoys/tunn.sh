package webproxy

import (
	"maps"
	"net"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

const (
	// rewriteWildcard matches any HTTP <node>.tunn:<port> origin without an
	// explicit per-origin rule.
	rewriteWildcard = "*"

	// maxRecentOrigins bounds the in-memory LRU of recently seen HTTP .tunn
	// origins exposed to the Device Panel.
	maxRecentOrigins = 20
)

// RecentOrigin records a recently visited HTTP <node>.tunn:<port> origin.
type RecentOrigin struct {
	Origin     string    `json:"origin"`
	LastStatus int       `json:"last_status"`
	LastSeen   time.Time `json:"last_seen"`
}

// HostRejection describes an HTTP document response where a backend dev server
// appears to have rejected the .tunn Host header.
type HostRejection = httprewrite.HostRejection

// normalizeRewriteRules keeps "*" and valid normalized <node>.tunn:<port> keys,
// dropping invalid entries.
func normalizeRewriteRules(rules map[string]bool) map[string]bool {
	if len(rules) == 0 {
		return nil
	}
	out := make(map[string]bool, len(rules))
	for k, v := range rules {
		if strings.TrimSpace(k) == rewriteWildcard {
			out[rewriteWildcard] = v
			continue
		}
		if norm := httprewrite.NormalizeOrigin(k); norm != "" {
			out[norm] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SetRewriteRules atomically replaces the Host-header rewrite policy map.
// Keys may be "*" (global default) or canonical <node>.tunn:<port> origins;
// invalid keys are dropped.
func (h *Handler) SetRewriteRules(rules map[string]bool) {
	norm := normalizeRewriteRules(rules)
	h.rewriteMu.Lock()
	h.rewriteRules = norm
	h.rewriteMu.Unlock()
}

// RewriteRules returns a copy of the active Host-header rewrite policy map.
func (h *Handler) RewriteRules() map[string]bool {
	h.rewriteMu.RLock()
	defer h.rewriteMu.RUnlock()
	if len(h.rewriteRules) == 0 {
		return nil
	}
	return maps.Clone(h.rewriteRules)
}

// ShouldRewriteHost reports whether Host-header rewriting is enabled for the
// given host (e.g. "hel1.tunn") and port. Non-.tunn hosts or invalid ports
// return false.
func (h *Handler) ShouldRewriteHost(host string, port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	node, ok := naming.ParseTunnHost(host)
	if !ok {
		return false
	}
	enabled, _ := h.shouldRewrite(node+naming.TargetSuffix, port)
	return enabled
}

// shouldRewrite reports whether Host-header rewriting is enabled for origHost:port
// and whether an explicit per-origin rule matched (as opposed to "*" or default false).
func (h *Handler) shouldRewrite(origHost string, port int) (enabled bool, explicit bool) {
	key := origHost + ":" + strconv.Itoa(port)
	h.rewriteMu.RLock()
	defer h.rewriteMu.RUnlock()
	if v, ok := h.rewriteRules[key]; ok {
		return v, true
	}
	if v, ok := h.rewriteRules[rewriteWildcard]; ok {
		return v, false
	}
	return false, false
}

// HandleHostRejection forwards a dev-server Host-header rejection to
// Config.OnHostRejected only when Host rewriting is off and no explicit
// per-origin rule exists for hr.Origin.
func (h *Handler) HandleHostRejection(hr HostRejection) string {
	if h == nil || h.cfg.OnHostRejected == nil {
		return ""
	}
	host, portStr, err := net.SplitHostPort(hr.Origin)
	if err != nil {
		return ""
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return ""
	}
	node, ok := naming.ParseTunnHost(host)
	if !ok {
		return ""
	}
	rewrite, explicit := h.shouldRewrite(node+naming.TargetSuffix, port)
	if rewrite || explicit {
		return ""
	}
	return h.cfg.OnHostRejected(hr)
}

// RecordRecentOrigin inserts or moves origin to the front of the bounded LRU.
func (h *Handler) RecordRecentOrigin(origin string, status int) {
	h.recordRecentOrigin(origin, status)
}

// recordRecentOrigin inserts or moves origin to the front of the bounded LRU.
func (h *Handler) recordRecentOrigin(origin string, status int) {
	now := time.Now()
	h.recentMu.Lock()
	defer h.recentMu.Unlock()
	for i, entry := range h.recent {
		if entry.Origin == origin {
			entry.LastStatus = status
			entry.LastSeen = now
			copy(h.recent[1:i+1], h.recent[0:i])
			h.recent[0] = entry
			return
		}
	}
	if len(h.recent) >= maxRecentOrigins {
		copy(h.recent[1:], h.recent[0:maxRecentOrigins-1])
		h.recent[0] = RecentOrigin{Origin: origin, LastStatus: status, LastSeen: now}
		return
	}
	h.recent = append(h.recent, RecentOrigin{})
	copy(h.recent[1:], h.recent[0:len(h.recent)-1])
	h.recent[0] = RecentOrigin{Origin: origin, LastStatus: status, LastSeen: now}
}

// RecentOrigins returns recently seen HTTP <node>.tunn:<port> origins in
// most-recently-seen-first order.
func (h *Handler) RecentOrigins() []RecentOrigin {
	h.recentMu.Lock()
	defer h.recentMu.Unlock()
	if len(h.recent) == 0 {
		return nil
	}
	out := make([]RecentOrigin, len(h.recent))
	copy(out, h.recent)
	return out
}
