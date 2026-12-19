package device

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

// NetMonitor returns a link.NetMonitor backed by internal/netmon's shared
// process-wide watcher and Fingerprint.
func NetMonitor() link.NetMonitor {
	return netmonAdapter{}
}

type netmonAdapter struct{}

func (netmonAdapter) Subscribe(ctx context.Context) (<-chan link.NetChange, func()) {
	return netmon.Subscribe(ctx)
}

func (netmonAdapter) Fingerprint() string {
	return netmon.Fingerprint()
}

// ListenUDP binds a local UDP socket and tunes its kernel send/receive buffers
// via internal/netwin.TuneUDPBuffers.
func ListenUDP(network, addr string) (net.PacketConn, error) {
	pc, err := net.ListenPacket(network, addr)
	if err != nil {
		return nil, err
	}
	if uc, ok := pc.(*net.UDPConn); ok {
		netwin.TuneUDPBuffers(uc)
	}
	return pc, nil
}

// ListenUDPWithControl binds a local UDP socket with an optional syscall
// control hook (e.g. mobile VPN socket protection) and tunes its kernel
// send/receive buffers via internal/netwin.TuneUDPBuffers.
func ListenUDPWithControl(ctrl func(network, address string, c syscall.RawConn) error) func(network, addr string) (net.PacketConn, error) {
	if ctrl == nil {
		return ListenUDP
	}
	return func(network, addr string) (net.PacketConn, error) {
		lc := net.ListenConfig{Control: ctrl}
		pc, err := lc.ListenPacket(context.Background(), network, addr)
		if err != nil {
			return nil, err
		}
		if uc, ok := pc.(*net.UDPConn); ok {
			netwin.TuneUDPBuffers(uc)
		}
		return pc, nil
	}
}

// QuietStdLog silences the standard logger once unless TUNN_DEBUG is true.
func QuietStdLog() {
	dial.QuietStdLog(env.Bool("TUNN_DEBUG", false))
}

// ResolveRoom returns the room ID for passive mDNS LAN discovery using
// precedence: explicit -> TUNN_ROOM env -> $stateDir/daemon.json ("room").
func ResolveRoom(explicit, stateDir string) string {
	if room := strings.TrimSpace(explicit); room != "" {
		return room
	}
	if room := strings.TrimSpace(os.Getenv("TUNN_ROOM")); room != "" {
		return room
	}
	if stateDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(stateDir, "daemon.json"))
	if err != nil {
		return ""
	}
	var st struct {
		Room string `json:"room"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return ""
	}
	return strings.TrimSpace(st.Room)
}

// ApplyDialEnv populates cfg with tunn.sh's host-side defaults resolved from
// TUNN_* environment variables, the room fallback (TUNN_ROOM / $stateDir/daemon.json),
// file-backed CacheStore (when cacheDir != "" and cfg.Cache == nil), NetMonitor,
// and ListenUDP. Fields already explicitly set on cfg are preserved.
func ApplyDialEnv(cfg *dial.Config, cacheDir, stateDir string) {
	if cfg.StunPrimary == "" {
		cfg.StunPrimary = os.Getenv(stun.EnvPrimary)
	}
	if cfg.StunSecondary == "" {
		cfg.StunSecondary = os.Getenv(stun.EnvSecondary)
	}
	if cfg.Room == "" {
		cfg.Room = ResolveRoom("", stateDir)
	}
	if cfg.Cache == nil && cacheDir != "" {
		cfg.Cache = NewFileStore(cacheDir)
	}
	if cfg.NetMonitor == nil {
		cfg.NetMonitor = NetMonitor()
	}
	if cfg.ListenUDP == nil {
		if cfg.SocketControl != nil {
			cfg.ListenUDP = ListenUDPWithControl(cfg.SocketControl)
		} else {
			cfg.ListenUDP = ListenUDP
		}
	}
	if !cfg.DisableResume && !env.Bool("TUNN_RESUME", true) {
		cfg.DisableResume = true
	}
	if !cfg.DisableUpgrade && !env.Bool("TUNN_UPGRADE", true) {
		cfg.DisableUpgrade = true
	}
	if !cfg.DisableRelayFirst && !env.Bool("TUNN_RELAY_FIRST", true) {
		cfg.DisableRelayFirst = true
	}
	if !cfg.DisablePeerRelay && !env.Bool("TUNN_PEER_RELAY", true) {
		cfg.DisablePeerRelay = true
	}
	if !cfg.DisableMDNS && !env.Bool("TUNN_MDNS", true) {
		cfg.DisableMDNS = true
	}
	if !cfg.Disable0RTT && !env.Bool("TUNN_0RTT", true) {
		cfg.Disable0RTT = true
	}
	if !cfg.DisablePeerCache && !env.Bool("TUNN_PEER_CACHE", true) {
		cfg.DisablePeerCache = true
	}
	if !cfg.DisableNATCache && !env.Bool("TUNN_NAT_CACHE", true) {
		cfg.DisableNATCache = true
	}
	if !cfg.Debug && env.Bool("TUNN_DEBUG", false) {
		cfg.Debug = true
	}
}
