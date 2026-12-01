// Command webharness runs a throwaway tunn.sh for browser tests and local
// web development (never deployed): an in-memory server with the relay, one
// room, one real node ("devbox", this machine, via stock ssh), and one
// pairing link that is approved automatically when a browser claims it.
//
// It prints one JSON line {"link", "relay", "room", "node"} once ready and
// serves until killed.
//
//	go run ./e2e/webharness --app-url http://localhost:5173
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/e2e/internal/port"
	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/server"
	"tunn.sh/internal/store"
)

func main() {
	appURL := flag.String("app-url", "http://localhost:5173", "the page (pairing links, allowed origin)")
	webPort := flag.Int("web-port", 0, "relay port (0 = any free port)")
	flag.Parse()
	log.SetOutput(os.Stderr)

	dir, err := os.MkdirTemp("", "tunn-webharness")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	sshPort, wport := freePort(), *webPort
	if wport == 0 {
		wport = freePort()
	}
	relay := fmt.Sprintf("ws://127.0.0.1:%d", wport)
	srv, err := server.New(server.Config{
		Addr:        fmt.Sprintf("127.0.0.1:%d", sshPort),
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		Public:      fmt.Sprintf("127.0.0.1:%d", sshPort),
		WebAddr:     fmt.Sprintf("127.0.0.1:%d", wport),
		AppURL:      *appURL,
		RelayURL:    relay,
	})
	if err != nil {
		log.Fatal(err)
	}
	go func() { log.Println(srv.SSH.ListenAndServe()) }()
	go func() { log.Println(srv.Web.ListenAndServe()) }()

	adminPub, _ := newKey(dir, "admin")
	nodePub, nodeKeyFile := newKey(dir, "devbox")
	room, err := srv.Mesh.Store.CreateRoom(adminPub)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := srv.Mesh.AddMember(room.ID, nodePub, "devbox", store.Access{Node: true}); err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		err := node.Run(ctx, node.Config{
			Server: fmt.Sprintf("127.0.0.1:%d", sshPort),
			SSH: []string{"ssh", "-i", nodeKeyFile, "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=no",
				"-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "BatchMode=yes"},
			CacheDir: filepath.Join(dir, "cache"),
			StateDir: filepath.Join(dir, "state"),
			// The node resolves its data dir the way production does, from $HOME,
			// so uploads land in $HOME/.local/share/tunn.sh/uploads — which the
			// browser e2e asserts against — rather than a throwaway temp dir.
			DataDir: env.DataDir(),
			Log:     os.Stderr,
		})
		if err != nil {
			log.Fatalf("node: %v", err)
		}
	}()
	for deadline := time.Now().Add(20 * time.Second); len(srv.Mesh.Online(room.ID)) == 0; {
		if time.Now().After(deadline) {
			log.Fatal("node did not connect")
		}
		time.Sleep(50 * time.Millisecond)
	}

	l := srv.Pair.Create(room.ID, pair.KindDevice)
	go autoApprove(srv, l)
	b, _ := json.Marshal(map[string]string{"link": srv.PairLink(l.Secret), "relay": relay, "room": room.ID, "node": "devbox"})
	fmt.Println(string(b))
	<-ctx.Done()
}

// autoApprove plays the admin pressing y in the TUI.
func autoApprove(srv *server.Server, l *pair.Link) {
	for !l.Done() {
		if _, ok := l.Pending(); ok {
			err := l.Approve(func(c pair.Claim) (string, error) {
				mem, err := srv.Mesh.AddDevice(l.Room, c.Key, c.Label)
				return mem.Name, err
			})
			log.Printf("webharness: approved browser (%v)", err)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func newKey(dir, name string) (pub, file string) {
	pk, sk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(sk, name)
	if err != nil {
		log.Fatal(err)
	}
	file = filepath.Join(dir, name)
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		log.Fatal(err)
	}
	spk, _ := gossh.NewPublicKey(pk)
	return store.KeyString(spk), file
}

func freePort() int {
	p, err := port.Get()
	if err != nil {
		log.Fatal(err)
	}
	return p
}
