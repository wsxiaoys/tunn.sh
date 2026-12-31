package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Public is how clients reach tunn.sh ("tunn.sh" or "host:port").
type Public struct {
	Host string
	Port string // "22" when omitted
}

// ParsePublic parses "host" or "host:port".
func ParsePublic(s string) Public {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return Public{Host: h, Port: p}
	}
	return Public{Host: s, Port: "22"}
}

// Jump is the value for `ssh -J`.
func (p Public) Jump() string {
	if p.Port == "22" || p.Port == "" {
		return p.Host
	}
	return net.JoinHostPort(p.Host, p.Port)
}

// SSH is the stock ssh invocation reaching tunn.sh ("ssh tunn.sh",
// "ssh -p 2222 localhost").
func (p Public) SSH() string {
	if p.Port == "22" || p.Port == "" {
		return "ssh " + p.Host
	}
	return "ssh -p " + p.Port + " " + p.Host
}

// SkillSCP is the command to copy the tunn agent skill from skills@<host>.
func (p Public) SkillSCP() string {
	host := p.Host
	if host == "" {
		host = "tunn.sh"
	}
	if p.Port == "22" || p.Port == "" {
		return "mkdir -p ~/.agents/skills && scp -r skills@" + host + ":tunn ~/.agents/skills/"
	}
	return "mkdir -p ~/.agents/skills && scp -P " + p.Port + " -r skills@" + host + ":tunn ~/.agents/skills/"
}

// ── client binaries ────────────────────────────────────────────────────────

// client is one `tunn` binary known to this server, either present on disk
// (path != "") or referenced by checksum from manifest.json / SHA256SUMS (path == "").
type client struct {
	path      string
	filename  string // e.g. "tunn-linux-amd64", "tunn-windows-amd64.exe"
	platform  string // "darwin/arm64"
	fixedHash string // sha256 from manifest.json or SHA256SUMS when path == ""

	mu   sync.Mutex
	size int64
	mod  time.Time
	hash string
}

// clientSet is the set of `tunn` binaries this server can hand out, keyed by
// "<os>/<arch>" ("linux/amd64", "linux/arm64", "darwin/arm64").
type clientSet struct {
	byPlatform map[string]*client
	platforms  []string // sorted
}

func newClientSet() *clientSet {
	return &clientSet{byPlatform: map[string]*client{}}
}

// clientFilename returns the release artifact filename for platform (e.g.
// "tunn-linux-amd64" or "tunn-windows-amd64.exe").
func clientFilename(platform string) (string, bool) {
	goos, goarch, ok := strings.Cut(platform, "/")
	if !ok {
		return "", false
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", false
	}
	switch goos {
	case "linux", "darwin":
		return "tunn-" + goos + "-" + goarch, true
	case "windows":
		return "tunn-windows-" + goarch + ".exe", true
	default:
		return "", false
	}
}

func (cs *clientSet) add(platform, path string) {
	if cs.byPlatform == nil {
		cs.byPlatform = map[string]*client{}
	}
	if _, ok := cs.byPlatform[platform]; !ok {
		cs.platforms = append(cs.platforms, platform)
		sort.Strings(cs.platforms)
	}
	filename := filepath.Base(path)
	if _, ok := parseClientName(filename); !ok {
		if fn, ok := clientFilename(platform); ok {
			filename = fn
		}
	}
	cs.byPlatform[platform] = &client{path: path, filename: filename, platform: platform}
}

func (cs *clientSet) addSum(platform, filename, sum string) {
	if cs.byPlatform == nil {
		cs.byPlatform = map[string]*client{}
	}
	if _, ok := cs.byPlatform[platform]; !ok {
		cs.platforms = append(cs.platforms, platform)
		sort.Strings(cs.platforms)
	}
	cs.byPlatform[platform] = &client{filename: filename, platform: platform, fixedHash: sum}
}

func (cs *clientSet) hasLocalFiles() bool {
	if cs == nil {
		return false
	}
	for _, c := range cs.byPlatform {
		if c.path != "" {
			return true
		}
	}
	return false
}

func (cs *clientSet) get(platform string) (*client, bool) {
	c, ok := cs.byPlatform[platform]
	return c, ok
}

func (cs *clientSet) empty() bool { return len(cs.byPlatform) == 0 }

func (cs *clientSet) list() string { return strings.Join(cs.platforms, ", ") }

// parseClientName recognizes the release artifact names tunn-<os>-<arch>
// (and tunn-windows-<arch>.exe for Windows).
func parseClientName(name string) (platform string, ok bool) {
	if !strings.HasPrefix(name, "tunn-") {
		return "", false
	}
	rest := strings.TrimPrefix(name, "tunn-")
	hasExe := strings.HasSuffix(rest, ".exe")
	if hasExe {
		rest = strings.TrimSuffix(rest, ".exe")
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 2 {
		return "", false
	}
	switch parts[0] {
	case "linux", "darwin":
		if hasExe {
			return "", false
		}
	case "windows":
		if !hasExe {
			return "", false
		}
	default:
		return "", false
	}
	switch parts[1] {
	case "amd64", "arm64":
	default:
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

func isValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// parseSHA256SUMS merges checksum entries from a SHA256SUMS manifest into cs.
// Existing entries (e.g. on-disk binaries) take precedence.
func parseSHA256SUMS(cs *clientSet, data []byte) error {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		name := filepath.Base(strings.TrimPrefix(fields[1], "*"))
		platform, ok := parseClientName(name)
		if !ok {
			continue
		}
		if !isValidSHA256(sum) {
			return fmt.Errorf("clients: invalid sha256 for %s in SHA256SUMS", name)
		}
		if _, exists := cs.byPlatform[platform]; !exists {
			cs.addSum(platform, name, sum)
		}
	}
	return nil
}

type clientManifest struct {
	V       int               `json:"v"`
	Clients map[string]string `json:"clients"`
}

// parseManifestJSON merges checksum entries from a release manifest.json into
// cs. Existing entries (e.g. on-disk binaries) take precedence.
func parseManifestJSON(cs *clientSet, data []byte) error {
	var m clientManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("clients: parse manifest.json: %w", err)
	}
	if m.V != 1 {
		return fmt.Errorf("clients: unsupported manifest.json version %d", m.V)
	}
	for platform, rawSum := range m.Clients {
		name, ok := clientFilename(platform)
		if !ok {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(rawSum))
		if !isValidSHA256(sum) {
			return fmt.Errorf("clients: invalid sha256 for %s in manifest.json", platform)
		}
		if _, exists := cs.byPlatform[platform]; !exists {
			cs.addSum(platform, name, sum)
		}
	}
	return nil
}

// loadClientSet builds the set from a directory of tunn-<os>-<arch> files,
// a release manifest.json, and/or a legacy SHA256SUMS file, or from a single
// client binary for the server's own platform. Precedence is: on-disk binaries
// > manifest.json > SHA256SUMS.
func loadClientSet(clientPath, clientsDir string) (*clientSet, error) {
	cs := newClientSet()
	if clientsDir != "" {
		entries, err := os.ReadDir(clientsDir)
		if err != nil {
			return nil, fmt.Errorf("clients: %w", err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			platform, ok := parseClientName(e.Name())
			if !ok {
				continue
			}
			cs.add(platform, filepath.Join(clientsDir, e.Name()))
		}
		manifestPath := filepath.Join(clientsDir, "manifest.json")
		mdata, merr := os.ReadFile(manifestPath)
		if merr != nil && !os.IsNotExist(merr) {
			return nil, fmt.Errorf("clients: %w", merr)
		}
		if merr == nil {
			if err := parseManifestJSON(cs, mdata); err != nil {
				return nil, err
			}
		}
		sumsPath := filepath.Join(clientsDir, "SHA256SUMS")
		data, err := os.ReadFile(sumsPath)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("clients: %w", err)
		}
		if err == nil {
			if err := parseSHA256SUMS(cs, data); err != nil {
				return nil, err
			}
		}
		if cs.empty() {
			return nil, fmt.Errorf("clients: no tunn-<os>-<arch> binaries, manifest.json, or SHA256SUMS entries in %s", clientsDir)
		}
		return cs, nil
	}
	if clientPath != "" {
		cs.add(runtime.GOOS+"/"+runtime.GOARCH, clientPath)
	}
	return cs, nil
}

// sum returns the sha256 of the client binary, or "" if unavailable.
func (c *client) sum() string {
	if c.path == "" {
		return c.fixedHash
	}
	fi, err := os.Stat(c.path)
	if err != nil || fi.IsDir() {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hash != "" && c.size == fi.Size() && c.mod.Equal(fi.ModTime()) {
		return c.hash
	}
	f, err := os.Open(c.path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	c.size, c.mod, c.hash = fi.Size(), fi.ModTime(), hex.EncodeToString(h.Sum(nil))
	return c.hash
}
