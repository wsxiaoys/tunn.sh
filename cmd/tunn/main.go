// Command tunn is the static client run on nodes. It is fetched and
// started by the bootstrapper printed by `ssh tunn.sh connect`:
//
//	ssh tunn.sh connect [--daemon] [--shell '<cmd>'] | sh
//
// Installing the daemon without --shell asks, with an arrow picker, what a
// plain login should run; a non-interactive install keeps the login shell.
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

	"tunn.sh/internal/node"
)

// Exit codes.
const (
	exitErr     = 1
	exitUsage   = 2
	exitRefused = 3 // tunn.sh refused this node; do not restart
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "connect" {
		fmt.Fprintln(os.Stderr, "usage: tunn connect --server <host[:port]> [--daemon] [--shell '<cmd>']")
		fmt.Fprintln(os.Stderr, "normally started via: ssh tunn.sh connect [--daemon] | sh")
		os.Exit(exitUsage)
	}
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	server := fs.String("server", "tunn.sh", "tunn.sh address (host or host:port)")
	daemon := fs.Bool("daemon", false, "install a user-level autostart unit and exit")
	shell := fs.String("shell", os.Getenv("TUNN_SHELL"), "command for plain interactive logins (asked for when installing)")
	_ = fs.Parse(os.Args[2:])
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
	// skill's short `ssh tunn.sh+<name>` form works for a tool (M5.2, M8).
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
