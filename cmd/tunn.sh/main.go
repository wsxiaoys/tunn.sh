// Command tunn.sh is the central SSH service of the tunn.sh mesh: machines
// dial out to it, rooms are managed in its Wish TUI, and `ssh -J` traffic
// to nodes is relayed end-to-end encrypted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"tunn.sh/internal/apns"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/server"
)

func main() {
	var (
		addr    = flag.String("addr", ":2222", "TCP address to listen on")
		rooms   = flag.String("rooms", "", "directory of room-<id>.json files (required unless TUNN_REDIS_URL is set)")
		key     = flag.String("key", "", "SSH host private key file (required unless TUNN_HOST_KEY is set; generated if absent)")
		client  = flag.String("client", defaultClient(), "the `tunn` client binary handed to nodes by `connect`")
		clients = flag.String("clients", "", "directory of tunn client binaries named tunn-<os>-<arch> (overrides --client)")
		public  = flag.String("public", "", `how clients reach this server: "tunn.sh" or "host:port" (default: 127.0.0.1:<addr port>)`)

		webAddr    = flag.String("web-addr", "", `relay.tunn.sh HTTP/WebSocket listen address, e.g. ":8080" ("" = no browser support)`)
		appURL     = flag.String("app-url", server.DefaultAppURL, "the web app pairing links point to")
		relayURL   = flag.String("relay-url", server.DefaultRelayURL, "how the web app reaches --web-addr (put in pairing links when not the default)")
		webOrigins = flag.String("web-origins", "", "comma-separated page origins allowed on the relay (default: --app-url's origin)")
		webIP      = flag.String("web-ip-header", "", `trusted proxy header with the client IP, e.g. "X-Real-IP"`)

		edgeAddr   = flag.String("edge-addr", "", `this edge's private inter-edge HOST:PORT, bound and advertised verbatim, or "auto" for this host's single ULA IPv6 address (fc00::/7) on :7443; never a wildcard, needs TUNN_REDIS_URL ("" = no listener)`)
		edgeRegion = flag.String("edge-region", "", `this edge's region, shown on the nodes whose tunnel it holds, e.g. "sin"; used with TUNN_REDIS_URL only ("" = none shown)`)

		stunAddr = flag.String("stun-addr", "", `UDP address of the optional STUN server for the direct path, e.g. "203.0.113.7:3478" ("" = off)`)

		sessionRate = flag.Int("session-rate", mesh.DefaultSessionRate, fmt.Sprintf("bytes per second each session to a node (ssh -J, browser terminal) may move, both directions together, after its first %d bytes (0 = no limit)", mesh.DefaultSessionBurst))
	)
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: tunn.sh (--rooms DIR | TUNN_REDIS_URL) (--key FILE | TUNN_HOST_KEY) [--addr :2222] [--public HOST[:PORT]] [--client PATH] [--clients DIR] [--web-addr :8080 …]")
		fmt.Fprintln(os.Stderr)
		flag.VisitAll(func(f *flag.Flag) {
			name, usage := flag.UnquoteUsage(f)
			fmt.Fprintf(os.Stderr, "  --%s %s\n    \t%s", f.Name, name, usage)
			if f.DefValue != "" {
				fmt.Fprintf(os.Stderr, " (default %q)", f.DefValue)
			}
			fmt.Fprintln(os.Stderr)
		})
	}
	flag.Parse()

	// The host key is either a file on disk (--key, generated on first run) or
	// inline text (TUNN_HOST_KEY), so instances can boot with the same identity
	// and no local volume. Exactly one source, never both.
	hostKeyPEM := os.Getenv("TUNN_HOST_KEY")
	// The rooms are either files on disk (--rooms) or in Redis (TUNN_REDIS_URL,
	// an env var like TUNN_HOST_KEY so its password stays out of argv).
	redisURL := os.Getenv("TUNN_REDIS_URL")
	if (*rooms == "" && redisURL == "") || (*key == "" && hostKeyPEM == "") {
		fmt.Fprintln(os.Stderr, "tunn.sh: a room store and a host key are required: --rooms DIR or TUNN_REDIS_URL, and --key FILE or TUNN_HOST_KEY inline, e.g.")
		fmt.Fprintln(os.Stderr, "  tunn.sh --rooms /var/lib/tunn.sh/rooms --key /etc/tunn.sh/host_ed25519")
		fmt.Fprintln(os.Stderr, "  TUNN_HOST_KEY=\"$(cat host_ed25519)\" tunn.sh --rooms /var/lib/tunn.sh/rooms")
		fmt.Fprintln(os.Stderr, "  TUNN_REDIS_URL=redis://localhost:6379/0 tunn.sh --key /etc/tunn.sh/host_ed25519")
		fmt.Fprintln(os.Stderr)
		flag.Usage()
		os.Exit(2)
	}
	if *key != "" && hostKeyPEM != "" {
		fmt.Fprintln(os.Stderr, "tunn.sh: --key and TUNN_HOST_KEY are both set; use one")
		fmt.Fprintln(os.Stderr)
		flag.Usage()
		os.Exit(2)
	}
	if *rooms != "" && redisURL != "" {
		fmt.Fprintln(os.Stderr, "tunn.sh: --rooms and TUNN_REDIS_URL are both set; use one")
		fmt.Fprintln(os.Stderr)
		flag.Usage()
		os.Exit(2)
	}

	if *public == "" {
		_, port, err := net.SplitHostPort(*addr)
		if err != nil {
			log.Fatalf("--addr: %v", err)
		}
		*public = net.JoinHostPort("127.0.0.1", port)
	}
	// filepath.Dir("") is ".", so only make room for a key file we will write.
	var dirs []string
	if *rooms != "" {
		dirs = append(dirs, *rooms)
	}
	if *key != "" {
		dirs = append(dirs, filepath.Dir(*key))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			log.Fatalf("mkdir: %v", err)
		}
	}

	srv, err := server.New(server.Config{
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
		APNS:        apns.ConfigFromEnv(),
	})
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	for _, w := range srv.Mesh.Store.Warnings() {
		log.Printf("warning: %s", w)
	}
	// Never log the key itself when it came in inline.
	hostKeyDesc := *key
	if hostKeyDesc == "" {
		hostKeyDesc = "inline (TUNN_HOST_KEY)"
	}
	// Nor the Redis URL, which may carry a password.
	roomsDesc := *rooms
	if redisURL != "" {
		roomsDesc = "redis (TUNN_REDIS_URL)"
	}
	log.Printf("tunn.sh listening on %s (public %s)", *addr, *public)
	if *clients != "" {
		log.Printf("  rooms: %s   key: %s   clients: %s", roomsDesc, hostKeyDesc, *clients)
	} else {
		log.Printf("  rooms: %s   key: %s   client: %s", roomsDesc, hostKeyDesc, *client)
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
	log.Printf("  apns: %s", srv.APNSDesc)
	if srv.Web != nil {
		log.Printf("  relay: %s (page %s, relay %s)", *webAddr, *appURL, *relayURL)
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
