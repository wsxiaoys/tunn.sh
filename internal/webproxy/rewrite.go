package webproxy

import (
	"maps"
	"mime"
	"net/http"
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

	// hostRejectionSniffLimit is the maximum number of response body bytes
	// inspected for dev-server Host-header rejection signatures.
	hostRejectionSniffLimit = 8192

	// maxRejectionSnippetLen caps the diagnostic snippet stored in a prompt.
	maxRejectionSnippetLen = 240
)

// RecentOrigin records a recently visited HTTP <node>.tunn:<port> origin.
type RecentOrigin struct {
	Origin     string    `json:"origin"`
	LastStatus int       `json:"last_status"`
	LastSeen   time.Time `json:"last_seen"`
}

// HostRejection describes an HTTP document response where a backend dev server
// appears to have rejected the .tunn Host header.
type HostRejection struct {
	Origin  string
	URL     string
	Status  int
	Snippet string
}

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
	origHost := httprewrite.NormalizeHost(host)
	if _, ok := naming.ParseTunnHost(origHost); !ok {
		return false
	}
	enabled, _ := h.shouldRewrite(origHost, port)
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

// isTopLevelDocNav reports whether r looks like a top-level browser document
// GET navigation (and not a fetch/XHR/subresource request).
func isTopLevelDocNav(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	sfd := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")))
	if sfd == "document" {
		return true
	}
	if sfd != "" {
		return false
	}
	sfm := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")))
	if sfm == "cors" {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// isSniffableRejectionResponse checks status code, encoding, and content-type
// preconditions before sniffing a response body for Host-header rejection.
func isSniffableRejectionResponse(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusMisdirectedRequest:
	default:
		return false
	}
	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if ce != "" && ce != "identity" {
		return false
	}
	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if ct == "" {
		return true
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	}
	return mt == "text/plain" || mt == "text/html"
}

// matchesHostRejectionBody reports whether body matches a known dev-server
// Host-header rejection message (Vite, webpack-dev-server/CRA/Angular, Django,
// Rails, or generic Host-header rejection).
func matchesHostRejectionBody(body []byte) bool {
	low := strings.ToLower(string(body))
	// Vite: "Blocked request. This host (...) is not allowed. ... server.allowedHosts"
	if strings.Contains(low, "blocked request") &&
		(strings.Contains(low, "not allowed") || strings.Contains(low, "server.allowedhosts")) {
		return true
	}
	// webpack-dev-server / CRA / Angular
	if strings.Contains(low, "invalid host header") {
		return true
	}
	// Django
	if strings.Contains(low, "disallowedhost") || strings.Contains(low, "invalid http_host header") {
		return true
	}
	// Rails
	if strings.Contains(low, "blocked hosts:") {
		return true
	}
	// Generic
	if strings.Contains(low, "host header") &&
		(strings.Contains(low, "not allowed") || strings.Contains(low, "rejected") || strings.Contains(low, "forbidden")) {
		return true
	}
	return false
}

// extractRejectionSnippet turns a raw rejection response body into a compact,
// single-line plain-text snippet suitable for display in the Device Panel.
func extractRejectionSnippet(body []byte) string {
	// Strip HTML tags coarsely if present so HTML error pages (Django/Rails)
	// stay readable in a single-line banner.
	var b strings.Builder
	b.Grow(min(len(body), maxRejectionSnippetLen*2))
	inTag := false
	for _, ch := range string(body) {
		switch ch {
		case '<':
			inTag = true
			b.WriteByte(' ')
		case '>':
			inTag = false
			b.WriteByte(' ')
		default:
			if !inTag {
				b.WriteRune(ch)
			}
		}
	}
	s := strings.Join(strings.Fields(b.String()), " ")
	if runes := []rune(s); len(runes) > maxRejectionSnippetLen {
		s = string(runes[:maxRejectionSnippetLen-1]) + "…"
	}
	return s
}
