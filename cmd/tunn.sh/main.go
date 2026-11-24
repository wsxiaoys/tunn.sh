// Command tunn.sh is the central SSH service of the tunn.sh mesh: machines
// dial out to it, admins manage rooms in its Wish TUI, and `ssh -J` traffic
// to agents and boxes is relayed end-to-end encrypted.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"charm.land/ssh"

	"tunn.sh/internal/server"
)

func main() {
	var (
		addr    = flag.String("addr", ":2222", "TCP address to listen on")
		rooms   = flag.String("rooms", "", "directory of room-<id>.json files (required)")
		hostKey = flag.String("key", "", "SSH host private key file (required; generated if absent)")
		client  = flag.String("client", defaultClient(), "the `tunn` client binary handed to nodes by `connect`")
		clients = flag.String("clients", "", "directory of tunn client binaries named tunn-<os>-<arch> (overrides --client)")
		public  = flag.String("public", "", `how clients reach this server: "tunn.sh" or "host:port" (default: 127.0.0.1:<addr port>)`)
	)
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: tunn.sh --rooms DIR --key FILE [--addr :2222] [--public HOST[:PORT]] [--client PATH] [--clients DIR]")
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

	if *rooms == "" || *hostKey == "" {
		fmt.Fprintln(os.Stderr, "tunn.sh: --rooms and --key are required, e.g.")
		fmt.Fprintln(os.Stderr, "  tunn.sh --rooms /var/lib/tunn.sh/rooms --key /etc/tunn.sh/host_ed25519")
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
	for _, d := range []string{*rooms, filepath.Dir(*hostKey)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			log.Fatalf("mkdir: %v", err)
		}
	}

	srv, err := server.New(server.Config{
		Addr:        *addr,
		HostKeyPath: *hostKey,
		RoomsDir:    *rooms,
		ClientPath:  *client,
		ClientsDir:  *clients,
		Public:      *public,
	})
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	for _, w := range srv.Mesh.Store.Warnings {
		log.Printf("warning: %s", w)
	}
	log.Printf("tunn.sh listening on %s (public %s)", *addr, *public)
	if *clients != "" {
		log.Printf("  rooms: %s   key: %s   clients: %s", *rooms, *hostKey, *clients)
	} else {
		log.Printf("  rooms: %s   key: %s   client: %s", *rooms, *hostKey, *client)
	}
	log.Printf("  admin: %s", srv.Public.SSH())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Printf("shutting down")
		_ = srv.SSH.Close()
	}()
	if err := srv.SSH.ListenAndServe(); err != nil && !errors.Is(err, ssh.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

// defaultClient is `tunn` next to this executable (make build puts both in bin/).
func defaultClient() string {
	exe, err := os.Executable()
	if err != nil {
		return "tunn"
	}
	return filepath.Join(filepath.Dir(exe), "tunn")
}
