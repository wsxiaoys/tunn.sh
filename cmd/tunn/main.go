// Command tunn is the static client run on nodes and, as `tunn dial`, the
// caller-side ProxyCommand agent for direct (LAN) links. The node is fetched
// and started by the bootstrapper printed by `ssh tunn.sh connect`:
//
//	ssh tunn.sh connect [--daemon] [--shell '<cmd>'] | sh
//
// Installing the daemon without --shell asks, with an arrow picker, what a
// plain login should run; a non-interactive install keeps the login shell.
//
//	ssh tunn.sh ssh-config --dial | sh      # writes the ProxyCommand block
//	<tunn> dial --relay tunn.sh <target> [port]
//
// `tunn dial` is exec'd by OpenSSH as the `ProxyCommand`; it is a byte pipe and
// must print nothing on stdout of its own.
//
// Environment: TUNN_SSH (ssh command, default "ssh"), TUNN_CACHE (cache dir,
// default ~/.cache/tunn.sh), TUNN_SHELL (default for --shell).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/node"
)

// Exit codes.
const (
	exitErr     = 1
	exitUsage   = 2
	exitRefused = 3 // tunn.sh refused this node; do not restart
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "connect":
		runConnect(os.Args[2:])
	case "dial":
		runDial(os.Args[2:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage:")
	fmt.Fprintln(os.Stderr, "  tunn connect --server <host[:port]> [--daemon] [--shell '<cmd>']")
	fmt.Fprintln(os.Stderr, "  tunn dial --relay <host[:port]> <target> [port]")
	fmt.Fprintln(os.Stderr, "normally started via: ssh tunn.sh connect [--daemon] | sh")
	os.Exit(exitUsage)
}

// runConnect installs the node: it pins the identity and writes the managed
// ssh block, then runs the node (or installs its daemon and exits).
func runConnect(args []string) {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	server := fs.String("server", "tunn.sh", "tunn.sh address (host or host:port)")
	daemon := fs.Bool("daemon", false, "install a user-level autostart unit and exit")
	shell := fs.String("shell", os.Getenv("TUNN_SHELL"), "command for plain interactive logins (asked for when installing)")
	_ = fs.Parse(args)
	shellSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "shell" {
			shellSet = true
		}
	})

	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	cfg := node.Config{
		Server:   *server,
		SSH:      sshCmd,
		CacheDir: cacheDir(),
		Shell:    strings.TrimSpace(*shell),
		Log:      os.Stderr,
	}

	// Pin the identity and define `Host tunn.sh+*` in ~/.ssh/config so the
	// skill's short `ssh tunn.sh+<name>` form works for a tool (M8).
	if _, err := node.InstallSSHConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: ssh config:", err)
	}

	if *daemon {
		if !shellSet && cfg.Shell == "" {
			chosen, interactive, err := node.ChooseShell("")
			switch {
			case err != nil:
				fmt.Fprintln(os.Stderr, "tunn.sh:", err)
				os.Exit(exitErr)
			case interactive:
				cfg.Shell = chosen
			default:
				fmt.Fprintf(os.Stderr, "tunn.sh: no terminal to ask which shell; using the login shell (%s).\n", node.LoginShellName())
				fmt.Fprintln(os.Stderr, "tunn.sh: pass --shell '<cmd>' to choose, e.g. --shell herdr")
			}
		}
		bin := filepath.Join(cfg.CacheDir, "tunn")
		if _, err := os.Stat(bin); err != nil {
			if exe, err := os.Executable(); err == nil {
				bin = exe
			}
		}
		path, err := node.InstallDaemon(cfg, bin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tunn.sh: --daemon:", err)
			os.Exit(exitErr)
		}
		what := "the login shell (" + node.LoginShellName() + ")"
		reinstall := "ssh tunn.sh connect --daemon | sh"
		if cfg.Shell != "" {
			what = cfg.Shell
			reinstall = "ssh tunn.sh connect --daemon --shell '" + cfg.Shell + "' | sh"
		}
		fmt.Fprintf(os.Stderr, "✔ installed %s\n  starts at login · reconnects automatically\n  `ssh %s+<node>` runs: %s\n  re-install without prompts: %s\n", path, node.RelayHost(cfg.Server), what, reinstall)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := node.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var fatal *node.FatalError
		if errors.As(err, &fatal) {
			os.Exit(exitRefused)
		}
		os.Exit(exitErr)
	}
}

// runDial is the ProxyCommand agent (`tunn dial`): it resolves the target's
// host candidates via the relay, connects directly when it can (LAN first,
// Happy Eyeballs), and falls back to the relay otherwise. Its stdout is
// OpenSSH's byte stream, so every diagnostic goes to stderr.
func runDial(args []string) {
	fs := flag.NewFlagSet("dial", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	_ = fs.Parse(args)
	rest := fs.Args()
	if len(rest) < 1 || len(rest) > 2 {
		fmt.Fprintln(os.Stderr, "usage: tunn dial --relay <host[:port]> <target> [port]")
		os.Exit(exitUsage)
	}
	target, port := rest[0], "22"
	if len(rest) == 2 {
		port = rest[1]
	}
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	err := dial.Run(context.Background(), dial.Config{
		Relay:    *relay,
		Target:   target,
		Port:     port,
		SSH:      sshCmd,
		CacheDir: cacheDir(),
		Log:      os.Stderr,
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: dial:", err)
		os.Exit(exitErr)
	}
}

func cacheDir() string {
	if d := os.Getenv("TUNN_CACHE"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".tunn.sh-cache"
	}
	return filepath.Join(home, ".cache", "tunn.sh")
}
