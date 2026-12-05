// Command tunn.sh is the central SSH service of the tunn.sh mesh: machines
// dial out to it, rooms are managed in its Wish TUI, and `ssh -J` traffic
// to nodes is relayed end-to-end encrypted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/server"
)

var errUsage = errors.New("usage")

func parseConfig(args []string, getenv func(string) string, stderr io.Writer) (server.Config, error) {
	fs := flag.NewFlagSet("tunn.sh", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		addr    = fs.String("addr", ":2222", "TCP address to listen on")
		rooms   = fs.String("rooms", "", "directory of room-<id>.json files (required unless TUNN_REDIS_URL is set)")
		key     = fs.String("key", "", "SSH host private key file (required unless TUNN_HOST_KEY is set; generated if absent)")
		client  = fs.String("client", defaultClient(), "the `tunn` client binary handed to nodes by `connect`")
		clients = fs.String("clients", "", "directory of tunn client binaries named tunn-<os>-<arch> (overrides --client)")
		public  = fs.String("public", "", `how clients reach this server: "tunn.sh" or "host:port" (default: 127.0.0.1:<addr port>)`)

		webAddr    = fs.String("web-addr", "", `relay.tunn.sh HTTP/WebSocket listen address, e.g. ":8080" ("" = off)`)
		appURL     = fs.String("app-url", server.DefaultAppURL, "the mobile app URL pairing links point to")
		relayURL   = fs.String("relay-url", server.DefaultRelayURL, "how the mobile app reaches --web-addr (put in pairing links when not the default)")
		webOrigins = fs.String("web-origins", "", "comma-separated page origins allowed on the relay (default: --app-url's origin)")
		webIP      = fs.String("web-ip-header", "", `trusted proxy header with the client IP, e.g. "X-Real-IP"`)

		edgeAddr   = fs.String("edge-addr", "", `this edge's private inter-edge HOST:PORT, bound and advertised verbatim, or "auto" for this host's single ULA IPv6 address (fc00::/7) on :7443; never a wildcard, needs TUNN_REDIS_URL ("" = no listener)`)
		edgeRegion = fs.String("edge-region", "", `this edge's region, shown on the nodes whose tunnel it holds, e.g. "sin"; used with TUNN_REDIS_URL only ("" = none shown)`)

		stunAddr = fs.String("stun-addr", "", `UDP address of the optional STUN server for the direct path, e.g. "203.0.113.7:3478" ("" = off)`)

		sessionRate = fs.Int("session-rate", mesh.DefaultSessionRate, fmt.Sprintf("bytes per second each session to a node (ssh -J) may move, both directions together, after its first %d bytes (0 = no limit)", mesh.DefaultSessionBurst))
	)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: tunn.sh (--rooms DIR | TUNN_REDIS_URL) (--key FILE | TUNN_HOST_KEY) [--addr :2222] [--public HOST[:PORT]] [--client PATH] [--clients DIR] [--web-addr :8080 …]")
		fmt.Fprintln(stderr)
		fs.VisitAll(func(f *flag.Flag) {
			name, usage := flag.UnquoteUsage(f)
			fmt.Fprintf(stderr, "  --%s %s\n    \t%s", f.Name, name, usage)
			if f.DefValue != "" {
				fmt.Fprintf(stderr, " (default %q)", f.DefValue)
			}
			fmt.Fprintln(stderr)
		})
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return server.Config{}, err
		}
		return server.Config{}, fmt.Errorf("%w: %v", errUsage, err)
	}

	// The host key is either a file on disk (--key, generated on first run) or
	// inline text (TUNN_HOST_KEY), so instances can boot with the same identity
	// and no local volume. Exactly one source, never both.
	hostKeyPEM := getenv("TUNN_HOST_KEY")
	// The rooms are either files on disk (--rooms) or in Redis (TUNN_REDIS_URL,
	// an env var like TUNN_HOST_KEY so its password stays out of argv).
	redisURL := getenv("TUNN_REDIS_URL")
	if (*rooms == "" && redisURL == "") || (*key == "" && hostKeyPEM == "") {
		fmt.Fprintln(stderr, "tunn.sh: a room store and a host key are required: --rooms DIR or TUNN_REDIS_URL, and --key FILE or TUNN_HOST_KEY inline, e.g.")
		fmt.Fprintln(stderr, "  tunn.sh --rooms /var/lib/tunn.sh/rooms --key /etc/tunn.sh/host_ed25519")
		fmt.Fprintln(stderr, "  TUNN_HOST_KEY=\"$(cat host_ed25519)\" tunn.sh --rooms /var/lib/tunn.sh/rooms")
		fmt.Fprintln(stderr, "  TUNN_REDIS_URL=redis://localhost:6379/0 tunn.sh --key /etc/tunn.sh/host_ed25519")
		fmt.Fprintln(stderr)
		fs.Usage()
		return server.Config{}, fmt.Errorf("%w: missing room store or host key", errUsage)
	}
	if *key != "" && hostKeyPEM != "" {
		fmt.Fprintln(stderr, "tunn.sh: --key and TUNN_HOST_KEY are both set; use one")
		fmt.Fprintln(stderr)
		fs.Usage()
		return server.Config{}, fmt.Errorf("%w: --key and TUNN_HOST_KEY are both set", errUsage)
	}
	if *rooms != "" && redisURL != "" {
		fmt.Fprintln(stderr, "tunn.sh: --rooms and TUNN_REDIS_URL are both set; use one")
		fmt.Fprintln(stderr)
		fs.Usage()
		return server.Config{}, fmt.Errorf("%w: --rooms and TUNN_REDIS_URL are both set", errUsage)
	}

	if *public == "" {
		_, port, err := net.SplitHostPort(*addr)
		if err != nil {
			return server.Config{}, fmt.Errorf("--addr: %w", err)
		}
		*public = net.JoinHostPort("127.0.0.1", port)
	}

	return server.Config{
		Addr:        *addr,
		HostKeyPath: *key,
		HostKeyPEM:  []byte(hostKeyPEM),
		RoomsDir:    *rooms,
		RedisURL:    redisURL,
		ClientPath:  *client,
		ClientsDir:  *clients,
		Public:      *public,
		WebAddr:     *webAddr,
		AppURL:      *appURL,
		RelayURL:    *relayURL,
		WebOrigins:  splitList(*webOrigins),
		WebIPHeader: *webIP,
		EdgeAddr:    *edgeAddr,
		EdgeRegion:  *edgeRegion,
		SessionRate: *sessionRate,
		STUNAddr:    *stunAddr,
	}, nil
}

func main() {
	cfg, err := parseConfig(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		log.Fatal(err)
	}

	// filepath.Dir("") is ".", so only make room for a key file we will write.
	var dirs []string
	if cfg.RoomsDir != "" {
		dirs = append(dirs, cfg.RoomsDir)
	}
	if cfg.HostKeyPath != "" {
		dirs = append(dirs, filepath.Dir(cfg.HostKeyPath))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			log.Fatalf("mkdir: %v", err)
		}
	}

	srv, err := server.New(cfg)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	for _, w := range srv.Mesh.Store.Warnings() {
		log.Printf("warning: %s", w)
	}
	// Never log the key itself when it came in inline.
	hostKeyDesc := cfg.HostKeyPath
	if hostKeyDesc == "" {
		hostKeyDesc = "inline (TUNN_HOST_KEY)"
	}
	// Nor the Redis URL, which may carry a password.
	roomsDesc := cfg.RoomsDir
	if cfg.RedisURL != "" {
		roomsDesc = "redis (TUNN_REDIS_URL)"
	}
	log.Printf("tunn.sh listening on %s (public %s)", cfg.Addr, cfg.Public)
	if cfg.ClientsDir != "" {
		log.Printf("  rooms: %s   key: %s   clients: %s", roomsDesc, hostKeyDesc, cfg.ClientsDir)
	} else {
		log.Printf("  rooms: %s   key: %s   client: %s", roomsDesc, hostKeyDesc, cfg.ClientPath)
	}
	log.Printf("  store, mesh, pairing: %s", srv.Live)
	log.Printf("  tui: %s", srv.Public.SSH())
	if srv.InterEdge != nil {
		log.Printf("  inter-edge: %s", srv.EdgeAddr)
	} else {
		log.Printf("  inter-edge: off")
	}
	if srv.StunAddr != "" {
		log.Printf("  stun: %s", srv.StunAddr)
	}
	if srv.Web != nil {
		log.Printf("  relay: %s (page %s, relay %s)", cfg.WebAddr, cfg.AppURL, cfg.RelayURL)
		go func() {
			if err := srv.Web.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("relay: %v", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.SSH.ListenAndServe() }()
	select {
	case err := <-served:
		log.Fatalf("serve: %v", err)
	case <-ctx.Done():
	}
	stop() // a second signal is not caught: it ends the process at once
	srv.Drain()
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// defaultClient is `tunn` next to this executable (make build puts both in bin/).
func defaultClient() string {
	exe, err := os.Executable()
	if err != nil {
		return "tunn"
	}
	return filepath.Join(filepath.Dir(exe), "tunn")
}
