// Command tunn.sh is an SSH endpoint that provides capped network egress via
// native `ssh -D` dynamic forwarding.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"charm.land/ssh"

	"tunn.sh/internal/config"
	"tunn.sh/internal/registry"
	"tunn.sh/internal/server"
)

func main() {
	var (
		addr     = flag.String("addr", ":2222", "TCP address to listen on")
		hostKey  = flag.String("host-key", defaultHostKeyPath(), "private host key path (generated if absent)")
		allowed  = flag.String("allowed-keys", "", "authorized_keys allowlist file (empty = accept any key, dev only)")
		speed    = flag.String("speed", "", "set both -down and -up, e.g. 100Mbps")
		down     = flag.String("down", "64KB/s", "per-key download cap (server -> client)")
		up       = flag.String("up", "16KB/s", "per-key upload cap (client -> server)")
		maxConns = flag.Int("max-conns", 1, "max concurrent authenticated connections per key")
		burst    = flag.Int("burst", registry.DefaultBurst, "token bucket burst size in bytes")
		tui      = flag.Bool("tui", true, "serve the Bubble Tea session view")
	)
	flag.Parse()

	downBps, err := config.ParseRate(*down)
	if err != nil {
		log.Fatalf("-down: %v", err)
	}
	upBps, err := config.ParseRate(*up)
	if err != nil {
		log.Fatalf("-up: %v", err)
	}
	if *speed != "" {
		both, err := config.ParseRate(*speed)
		if err != nil {
			log.Fatalf("-speed: %v", err)
		}
		downBps, upBps = both, both
	}

	if dir := filepath.Dir(*hostKey); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Fatalf("host key dir: %v", err)
		}
	}

	cfg := config.Config{
		Addr:            *addr,
		HostKeyPath:     *hostKey,
		AllowedKeys:     *allowed,
		DownBytesPerSec: downBps,
		UpBytesPerSec:   upBps,
		Burst:           *burst,
		MaxConns:        *maxConns,
		TUI:             *tui,
	}

	srv, err := server.New(cfg)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}

	authMode := "OPEN (accept any key)"
	if !srv.Allowlist.Open() {
		authMode = fmt.Sprintf("allowlist %s (%d keys)", *allowed, srv.Allowlist.Count())
	}
	log.Printf("tunn.sh listening on %s", *addr)
	log.Printf("  down=%s up=%s max-conns=%d", config.FormatRate(downBps), config.FormatRate(upBps), *maxConns)
	log.Printf("  auth: %s", authMode)

	// Stop on SIGINT/SIGTERM: close the listener and all live sessions.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Printf("shutting down")
		_ = srv.SSH.Close()
	}()

	if err := srv.SSH.ListenAndServe(); err != nil && err != ssh.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
}

func defaultHostKeyPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "tunn.sh_host_ed25519"
	}
	return filepath.Join(home, ".tunn.sh", "host_ed25519")
}
