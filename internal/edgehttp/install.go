package edgehttp

import (
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// ClientDownload describes a downloadable tunn client binary, either as a
// local filesystem path or as an external HTTPS redirect target.
type ClientDownload struct {
	Path        string // filesystem path to the binary (local dev/tests)
	RedirectURL string // external HTTPS URL to 302-redirect to (production)
	Filename    string // e.g. "tunn-darwin-arm64" or "tunn-windows-amd64.exe"
}

// Installer supplies the public HTTPS device install scripts and client
// binaries served at /install.sh, /install.ps1, and /dl/{os}/{arch}.
type Installer interface {
	InstallSH(baseURL string) string
	InstallPS1(baseURL string) string
	Download(goos, goarch string) (ClientDownload, bool)
}

func (s *Server) serveInstallSH(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, s.cfg.Installer.InstallSH(requestBaseURL(r)))
}

func (s *Server) serveInstallPS1(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, s.cfg.Installer.InstallPS1(requestBaseURL(r)))
}

func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request) {
	dl, ok := s.cfg.Installer.Download(r.PathValue("os"), r.PathValue("arch"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if dl.RedirectURL != "" {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, dl.RedirectURL, http.StatusFound)
		return
	}
	if dl.Path == "" {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(dl.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, dl.Filename, fi.ModTime(), f)
}

// requestBaseURL returns the public scheme+host base URL for installer download
// links (e.g. "https://tunn.sh" behind a TLS-terminating proxy, or
// "http://127.0.0.1:<port>" in local dev/tests). Untrusted or malformed Host
// headers fall back to siteHost so shell/PowerShell metacharacters can never
// be reflected into installer scripts.
func requestBaseURL(r *http.Request) string {
	host := sanitizeRequestHost(r.Host)
	return requestScheme(r, host) + "://" + host
}

// sanitizeRequestHost validates raw as a strict host[:port] (DNS name, IPv4,
// or bracketed IPv6, with an optional numeric port) and falls back to siteHost
// if raw is empty or contains anything unexpected.
func sanitizeRequestHost(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" {
		return siteHost
	}
	h, port := host, ""
	if sh, sp, err := net.SplitHostPort(host); err == nil {
		h, port = sh, sp
		p, perr := strconv.Atoi(port)
		if perr != nil || p < 1 || p > 65535 {
			return siteHost
		}
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		h = host[1 : len(host)-1]
	}
	if !isValidHostLiteral(h) {
		return siteHost
	}
	if port != "" {
		return net.JoinHostPort(h, port)
	}
	if strings.Contains(h, ":") {
		return "[" + h + "]"
	}
	return h
}

func isValidHostLiteral(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return true
	}
	// Strict DNS hostname: ASCII letters, digits, hyphens, and dots only.
	for i := 0; i < len(h); i++ {
		c := h[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return h[0] != '.' && h[0] != '-'
}

func requestScheme(r *http.Request, host string) string {
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		first, _, _ := strings.Cut(xf, ",")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case "http":
			return "http"
		case "https":
			return "https"
		}
	}
	if r.TLS != nil {
		return "https"
	}
	if isLoopbackHost(host) {
		return "http"
	}
	return "https"
}

func isLoopbackHost(host string) bool {
	h := host
	if sh, _, err := net.SplitHostPort(host); err == nil {
		h = sh
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		h = host[1 : len(host)-1]
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
