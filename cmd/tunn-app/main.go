package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/cmd/tunn-app/internal/observer"
	"tunn.sh/cmd/tunn-app/internal/workspace"
	"tunn.sh/pkg/ext"
)

const (
	exitErr   = 1
	exitUsage = 2
)

type setupResult struct {
	Claimed bool   `json:"claimed"`
	Muxer   string `json:"muxer,omitempty"`
	Shell   string `json:"shell,omitempty"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "version", "-version", "--version":
			fmt.Fprintln(stdout, versionString())
			return 0
		case "setup":
			return runSetup(args[1:], stdout, stderr, exec.LookPath, chooseMuxerInteractive)
		case "help", "-h", "--help":
			usage(stdout)
			return 0
		case "run":
			return runDaemon(args[1:], stderr)
		}
		if !strings.HasPrefix(args[0], "-") {
			fmt.Fprintf(stderr, "tunn-app: unknown subcommand %q\n", args[0])
			usage(stderr)
			return exitUsage
		}
	}
	return runDaemon(args, stderr)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  tunn-app [--socket <path>]          connect to daemon.sock and serve workspace APIs")
	fmt.Fprintln(w, "  tunn-app setup [--shell <cmd>]      configure terminal multiplexer in ext/app.json")
	fmt.Fprintln(w, "  tunn-app version                    print build version")
}

func runDaemon(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("tunn-app", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sockFlag := fs.String("socket", "", "path to tunn daemon.sock (defaults to ext.DefaultSocketPath())")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitUsage
	}

	sockPath := strings.TrimSpace(*sockFlag)
	if sockPath == "" {
		sockPath = ext.DefaultSocketPath()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := serveExtension(ctx, sockPath, workspace.DefaultConfigPath(), stderr); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "tunn-app: %v\n", err)
		return exitErr
	}
	return 0
}

func serveExtension(ctx context.Context, sockPath, cfgPath string, logw io.Writer) error {
	defer muxer.Close()

	shellFn := func() string {
		return workspace.EffectiveShell(cfgPath)
	}
	ws := workspace.NewServer(workspace.Config{
		Shell: shellFn,
	})

	var obs *observer.Observer
	client := ext.NewClient(ext.ClientConfig{
		Name:       "app",
		SocketPath: sockPath,
		OnConnected: func() {
			if obs != nil {
				go func() {
					sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					obs.SeedStatusFromSocket(sctx, sockPath)
				}()
			}
		},
		OnDisconnected: func(err error) {
			if obs != nil {
				obs.SetUplinkState(false, "", "")
			}
			if logw != nil && err != nil && ctx.Err() == nil {
				fmt.Fprintf(logw, "tunn-app: disconnected from daemon.sock: %v\n", err)
			}
		},
	})

	obs = observer.New(observer.Config{
		Shell:  shellFn,
		Uplink: client,
		Log:    logw,
	})

	client.HandleHTTP(ws.Handler())
	client.OnShell(ws.HandleShell)
	client.OnEvent(obs.HandleEvent)

	obsDone := make(chan struct{})
	go func() {
		defer close(obsDone)
		obs.Serve(ctx)
	}()

	err := client.Run(ctx)
	<-obsDone
	return err
}

func runSetup(
	args []string,
	stdout, stderr io.Writer,
	lookPath func(string) (string, error),
	picker func(preselect string, lookPath func(string) (string, error)) (string, bool, error),
) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	shellVal := fs.String("shell", "", "non-interactive shell command to evaluate as a muxer")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitUsage
	}

	shellFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "shell" {
			shellFlagSet = true
		}
	})

	cfgPath := workspace.DefaultConfigPath()
	if cfgPath == "" {
		fmt.Fprintln(stderr, "tunn-app: cannot resolve config path")
		return exitErr
	}

	if shellFlagSet {
		trimmed := strings.TrimSpace(*shellVal)
		prog, firstWord, known := workspace.IsKnownMuxerShell(trimmed)
		if !known {
			// Not a recognized muxer: leave app.json untouched so tunn treats it as bare prefs.Node.Shell.
			_ = json.NewEncoder(stdout).Encode(setupResult{Claimed: false})
			return 0
		}
		if lookPath != nil {
			if _, err := lookPath(firstWord); err != nil {
				fmt.Fprintf(stderr, "tunn-app: muxer %q is not installed (not found in PATH)\n", prog)
				return exitErr
			}
		}
		if err := workspace.SaveConfig(cfgPath, workspace.AppConfig{Shell: trimmed}); err != nil {
			fmt.Fprintf(stderr, "tunn-app: save %s: %v\n", cfgPath, err)
			return exitErr
		}
		_ = json.NewEncoder(stdout).Encode(setupResult{
			Claimed: true,
			Muxer:   prog,
			Shell:   trimmed,
		})
		return 0
	}

	// Interactive picker mode.
	existing, _ := workspace.LoadConfig(cfgPath)
	chosen, interactive, err := picker(existing.Shell, lookPath)
	if err != nil {
		fmt.Fprintf(stderr, "tunn-app: setup: %v\n", err)
		return exitErr
	}
	if !interactive {
		fmt.Fprintf(stderr, "tunn-app: no terminal to pick a multiplexer; leaving %s unchanged (use --shell <cmd>)\n", cfgPath)
		return 0
	}
	if err := workspace.SaveConfig(cfgPath, workspace.AppConfig{Shell: chosen}); err != nil {
		fmt.Fprintf(stderr, "tunn-app: save %s: %v\n", cfgPath, err)
		return exitErr
	}
	if chosen == "" {
		fmt.Fprintf(stderr, "tunn-app: configured login shell (%s) in %s\n", loginShellName(), cfgPath)
	} else {
		fmt.Fprintf(stderr, "tunn-app: configured %q in %s\n", chosen, cfgPath)
	}
	return 0
}
