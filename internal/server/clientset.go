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

// client is one `tunn` (or extension `tunn-<ext>`) binary known to this server,
// either present on disk (path != "") or referenced by checksum from
// manifest.json / manifest-ext.json / SHA256SUMS (path == "").
type client struct {
	path      string
	filename  string // e.g. "tunn-linux-amd64", "tunn-windows-amd64.exe"
	platform  string // "darwin/arm64"
	fixedHash string // sha256 from manifest or SHA256SUMS when path == ""
	version   string // optional SemVer string from manifest-ext.json

	mu   sync.Mutex
	size int64
	mod  time.Time
	hash string
}

// clientSet is the set of `tunn` core binaries (keyed by "<os>/<arch>") and
// generic extension binaries (keyed by ext name -> "<os>/<arch>") this server
// can hand out.
type clientSet struct {
	byPlatform map[string]*client
	platforms  []string // sorted

	extByName map[string]map[string]*client // extName -> platform -> *client
}

func newClientSet() *clientSet {
	return &clientSet{
		byPlatform: map[string]*client{},
		extByName:  map[string]map[string]*client{},
	}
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

// extArtifactFilename returns the release artifact filename for extension name
// and platform (e.g. "tunn-<name>-linux-amd64" or "tunn-<name>-windows-amd64.exe").
func extArtifactFilename(extName, platform string) (string, bool) {
	if !isValidExtName(extName) {
		return "", false
	}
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
		return "tunn-" + extName + "-" + goos + "-" + goarch, true
	case "windows":
		return "tunn-" + extName + "-windows-" + goarch + ".exe", true
	default:
		return "", false
	}
}

func isValidExtName(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
		} else {
			if !isLower && !isDigit && c != '-' {
				return false
			}
		}
	}
	return true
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

func (cs *clientSet) addExt(extName, platform, path string) {
	if cs.extByName == nil {
		cs.extByName = map[string]map[string]*client{}
	}
	if cs.extByName[extName] == nil {
		cs.extByName[extName] = map[string]*client{}
	}
	filename := filepath.Base(path)
	if _, _, ok := parseExtClientName(filename); !ok {
		if fn, ok := extArtifactFilename(extName, platform); ok {
			filename = fn
		}
	}
	cs.extByName[extName][platform] = &client{path: path, filename: filename, platform: platform}
}

func (cs *clientSet) addExtSum(extName, platform, filename, sum, version string) {
	if cs.extByName == nil {
		cs.extByName = map[string]map[string]*client{}
	}
	if cs.extByName[extName] == nil {
		cs.extByName[extName] = map[string]*client{}
	}
	cs.extByName[extName][platform] = &client{
		filename:  filename,
		platform:  platform,
		fixedHash: sum,
		version:   version,
	}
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
	for _, plats := range cs.extByName {
		for _, c := range plats {
			if c.path != "" {
				return true
			}
		}
	}
	return false
}

func (cs *clientSet) get(platform string) (*client, bool) {
	c, ok := cs.byPlatform[platform]
	return c, ok
}

func (cs *clientSet) getExt(extName, platform string) (*client, bool) {
	if cs == nil || cs.extByName == nil {
		return nil, false
	}
	plats, ok := cs.extByName[extName]
	if !ok {
		return nil, false
	}
	c, ok := plats[platform]
	return c, ok
}

func (cs *clientSet) listExtPlatforms(extName string) string {
	if cs == nil || cs.extByName == nil {
		return ""
	}
	plats := cs.extByName[extName]
	if len(plats) == 0 {
		return ""
	}
	names := make([]string, 0, len(plats))
	for p := range plats {
		names = append(names, p)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func (cs *clientSet) extForPlatform(platform string) map[string]*client {
	if cs == nil || len(cs.extByName) == 0 {
		return nil
	}
	var out map[string]*client
	for name, plats := range cs.extByName {
		if c, ok := plats[platform]; ok {
			if out == nil {
				out = make(map[string]*client)
			}
			out[name] = c
		}
	}
	return out
}

func (cs *clientSet) empty() bool { return len(cs.byPlatform) == 0 && len(cs.extByName) == 0 }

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

// parseExtClientName generically recognizes extension release artifact names
// tunn-<ext>-<os>-<arch> (and tunn-<ext>-windows-<arch>.exe for Windows).
// Core client binaries (tunn-<os>-<arch>[.exe]) return ok=false.
func parseExtClientName(name string) (extName, platform string, ok bool) {
	if !strings.HasPrefix(name, "tunn-") {
		return "", "", false
	}
	rest := strings.TrimPrefix(name, "tunn-")
	hasExe := strings.HasSuffix(rest, ".exe")
	if hasExe {
		rest = strings.TrimSuffix(rest, ".exe")
	}
	idxArch := strings.LastIndexByte(rest, '-')
	if idxArch <= 0 || idxArch == len(rest)-1 {
		return "", "", false
	}
	goarch := rest[idxArch+1:]
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", "", false
	}
	beforeArch := rest[:idxArch]
	idxOS := strings.LastIndexByte(beforeArch, '-')
	if idxOS <= 0 || idxOS == len(beforeArch)-1 {
		return "", "", false
	}
	goos := beforeArch[idxOS+1:]
	switch goos {
	case "linux", "darwin":
		if hasExe {
			return "", "", false
		}
	case "windows":
		if !hasExe {
			return "", "", false
		}
	default:
		return "", "", false
	}
	ext := beforeArch[:idxOS]
	if !isValidExtName(ext) {
		return "", "", false
	}
	return ext, goos + "/" + goarch, true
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
// Existing entries (e.g. on-disk binaries or manifest entries) take precedence.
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
		if platform, ok := parseClientName(name); ok {
			if !isValidSHA256(sum) {
				return fmt.Errorf("clients: invalid sha256 for %s in SHA256SUMS", name)
			}
			if _, exists := cs.byPlatform[platform]; !exists {
				cs.addSum(platform, name, sum)
			}
			continue
		}
		if extName, platform, ok := parseExtClientName(name); ok {
			if !isValidSHA256(sum) {
				return fmt.Errorf("clients: invalid sha256 for %s in SHA256SUMS", name)
			}
			if _, exists := cs.getExt(extName, platform); !exists {
				cs.addExtSum(extName, platform, name, sum, "")
			}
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

type extManifestArtifact struct {
	SHA256   string `json:"sha256"`
	Filename string `json:"filename"`
	Version  string `json:"version,omitempty"`
}

type extClientManifest struct {
	V          int                                       `json:"v"`
	Extensions map[string]map[string]extManifestArtifact `json:"extensions"`
}

// parseExtManifestJSON merges extension checksum entries from a release
// manifest-ext.json into cs. Existing entries (e.g. on-disk binaries) take
// precedence.
func parseExtManifestJSON(cs *clientSet, data []byte) error {
	var m extClientManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("clients: parse manifest-ext.json: %w", err)
	}
	if m.V != 1 {
		return fmt.Errorf("clients: unsupported manifest-ext.json version %d", m.V)
	}
	for extName, plats := range m.Extensions {
		if !isValidExtName(extName) {
			continue
		}
		for platform, art := range plats {
			fn := strings.TrimSpace(art.Filename)
			if fn == "" {
				var ok bool
				fn, ok = extArtifactFilename(extName, platform)
				if !ok {
					continue
				}
			}
			sum := strings.ToLower(strings.TrimSpace(art.SHA256))
			if !isValidSHA256(sum) {
				return fmt.Errorf("clients: invalid sha256 for %s %s in manifest-ext.json", extName, platform)
			}
			if _, exists := cs.getExt(extName, platform); !exists {
				cs.addExtSum(extName, platform, fn, sum, strings.TrimSpace(art.Version))
			}
		}
	}
	return nil
}

// loadClientSet builds the set from a directory of tunn-<os>-<arch> and
// tunn-<ext>-<os>-<arch> files, release manifest.json / manifest-ext.json,
// and/or a legacy SHA256SUMS file, or from a single client binary for the
// server's own platform. Precedence is: on-disk binaries > manifest*.json > SHA256SUMS.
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
			if platform, ok := parseClientName(e.Name()); ok {
				cs.add(platform, filepath.Join(clientsDir, e.Name()))
				continue
			}
			if extName, platform, ok := parseExtClientName(e.Name()); ok {
				cs.addExt(extName, platform, filepath.Join(clientsDir, e.Name()))
			}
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
		extManifestPath := filepath.Join(clientsDir, "manifest-ext.json")
		emdata, emerr := os.ReadFile(extManifestPath)
		if emerr != nil && !os.IsNotExist(emerr) {
			return nil, fmt.Errorf("clients: %w", emerr)
		}
		if emerr == nil {
			if err := parseExtManifestJSON(cs, emdata); err != nil {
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
