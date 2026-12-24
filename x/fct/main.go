package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

type App struct {
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
	now    func() time.Time
	runner Runner
}

func defaultApp() *App {
	return &App{
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
		now:    time.Now,
		runner: ExecRunner{},
	}
}

func main() {
	app := defaultApp()
	if err := app.run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "fct: %v\n", err)
		os.Exit(1)
	}
}

func (a *App) run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		a.printUsage(a.stdout)
		return nil
	}

	cmd := args[0]
	rest := args[1:]

	var err error
	switch cmd {
	case "-h", "--help", "help":
		a.printUsage(a.stdout)
		return nil
	case "init":
		err = a.cmdInit(rest)
	case "create":
		err = a.cmdCreate(rest)
	case "update":
		err = a.cmdUpdate(rest)
	case "list":
		err = a.cmdList(rest)
	case "show":
		err = a.cmdShow(rest)
	case "roles":
		err = a.cmdRoles(rest)
	case "start":
		err = a.cmdStart(rest)
	case "sync":
		err = a.cmdSync(ctx, rest)
	case "check":
		err = a.cmdCheck(rest)
	case "cleanup":
		err = a.cmdCleanup(ctx, rest)
	default:
		return fmt.Errorf("unknown subcommand %q (run 'fct help' for usage)", cmd)
	}
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func (a *App) printUsage(w io.Writer) {
	fmt.Fprint(w, `fct - lightweight multi-agent task orchestration over a tunn.sh room

Usage:
  fct init [--force]
  fct create <project> <id> [--title "..."] [--branch "..."]
  fct update <project> <id> [--status S] [--role R] [--tab T] [--round N] [--title "..."]
  fct list [--project P] [--active] [--json]
  fct show <project> <id>
  fct roles
  fct start <project> <id> --role <role> [--tab <tab>] [--json]
  fct sync <project> <id> <from-node> <to-node> [--base origin/master] [--dry-run]
  fct check [--stale 30m] [--json]
  fct cleanup [--node <node>] [--apply] [--prune-missing]

Environment:
  FCT_HOME      Task orchestration root (default: ~/fct)
  FCT_PROJECTS  Local projects root (default: ~/projects)
`)
}

// parseFlagsInterleaved allows flags to appear before or after positional arguments.
func parseFlagsInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs []string
	var posArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			posArgs = append(posArgs, arg)
			continue
		}

		// Handle -flag=value or --flag=value.
		trimmed := strings.TrimLeft(arg, "-")
		if eq := strings.IndexByte(trimmed, '='); eq >= 0 {
			flagArgs = append(flagArgs, arg)
			continue
		}

		flagArgs = append(flagArgs, arg)
		f := fs.Lookup(trimmed)
		if f == nil {
			// Let fs.Parse report the unknown flag error.
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}
