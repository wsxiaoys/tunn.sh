package edgehttp

import (
	"io"
	"net"
	"net/http"
	"os"
	"strings"
)

// ClientDownload describes a downloadable tunn client binary on disk.
type ClientDownload struct {
	Path     string // filesystem path to the binary
	Filename string // e.g. "tunn-darwin-arm64" or "tunn-windows-amd64.exe"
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
	if !ok || dl.Path == "" {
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
// "http://127.0.0.1:<port>" in local dev/tests).
func requestBaseURL(r *http.Request) string {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = siteHost
	}
	return requestScheme(r, host) + "://" + host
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
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
