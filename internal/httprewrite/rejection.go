package httprewrite

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"strings"
)

const (
	// hostRejectionSniffLimit is the maximum number of response body bytes
	// inspected for dev-server Host-header rejection signatures.
	hostRejectionSniffLimit = 8192

	// maxRejectionSnippetLen caps the diagnostic snippet stored in a prompt.
	maxRejectionSnippetLen = 240
)

// HostRejection describes an HTTP document response where a backend dev server
// appears to have rejected the .tunn Host header.
type HostRejection struct {
	Origin  string
	URL     string
	Status  int
	Snippet string
}

type multiReadCloser struct {
	io.Reader
	io.Closer
}

// SniffHostRejection inspects a plain-HTTP *.tunn response for known dev-server
// Host-header rejection pages (Vite, webpack-dev-server/CRA/Angular, Django,
// Rails, or generic Host-header rejections). Only top-level browser document
// GET navigations receiving an uncompressed text/plain or text/html 400/403/421
// response are sniffed; up to 8 KiB of resp.Body is read and seamlessly
// restored into resp.Body so callers always read the complete response body.
func SniffHostRejection(req *http.Request, resp *http.Response, origHost, port string) (HostRejection, bool) {
	if req == nil || resp == nil || resp.Body == nil {
		return HostRejection{}, false
	}
	if !IsTopLevelDocNav(req) || !IsSniffableRejectionResponse(resp) {
		return HostRejection{}, false
	}
	origBody := resp.Body
	sniffed, _ := io.ReadAll(io.LimitReader(origBody, hostRejectionSniffLimit))
	resp.Body = multiReadCloser{
		Reader: io.MultiReader(bytes.NewReader(sniffed), origBody),
		Closer: origBody,
	}
	if !MatchesHostRejectionBody(sniffed) {
		return HostRejection{}, false
	}
	normHost := normalizeHost(origHost)
	if port == "" {
		port = "80"
	}
	originKey := normHost + ":" + port
	origURL := "http://" + OrigHostHeader(normHost, port) + req.URL.RequestURI()
	return HostRejection{
		Origin:  originKey,
		URL:     origURL,
		Status:  resp.StatusCode,
		Snippet: ExtractRejectionSnippet(sniffed),
	}, true
}

// IsTopLevelDocNav reports whether r looks like a top-level browser document
// GET navigation (and not a fetch/XHR/subresource request).
func IsTopLevelDocNav(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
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

// IsSniffableRejectionResponse checks status code, encoding, and content-type
// preconditions before sniffing a response body for Host-header rejection.
func IsSniffableRejectionResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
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

// MatchesHostRejectionBody reports whether body matches a known dev-server
// Host-header rejection message (Vite, webpack-dev-server/CRA/Angular, Django,
// Rails, or generic Host-header rejection).
func MatchesHostRejectionBody(body []byte) bool {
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

// ExtractRejectionSnippet turns a raw rejection response body into a compact,
// single-line plain-text snippet suitable for display in the Device Panel.
func ExtractRejectionSnippet(body []byte) string {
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
