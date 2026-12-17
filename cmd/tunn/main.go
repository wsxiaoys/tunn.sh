// Command tunn is the static client run on nodes and, as `tunn dial`, the
// caller-side ProxyCommand agent for direct (LAN) links. The node is fetched
// and started by the bootstrapper printed by `ssh tunn.sh connect`:
//
//	ssh tunn.sh connect [--shell '<cmd>'] | sh
//
// `connect` installs the autostart unit, asking, with an arrow picker, what a
// plain login should run; a non-interactive install keeps the login shell.
// Where no user service manager is reachable (an unprivileged container or
// sandbox), it falls back to a self-managed detached `tunn _daemon` instead of
// failing. The unit runs `tunn _daemon` in the foreground; `tunn connect -f`
// runs the same loop directly for debug and CI (no daemon install, no prompt).
// `tunn status` reports whether that daemon is running and how it was installed;
// `tunn logs` tails its recent output wherever `status` says it is logged;
// `tunn disconnect` stops and removes the installation (the host key in $data
// and the managed ssh block are kept, so a later `connect` preserves the
// identity).
//
//	ssh tunn.sh install | sh         # installs tunn, ssh config, and agent skill
//	<tunn> install [--relay tunn.sh]
//	<tunn> dial [--relay tunn.sh] <target> [port]
//	<tunn> connect [--relay tunn.sh] [-f] [--shell '<cmd>']
//	<tunn> up [--port 22879] [--relay tunn.sh] [-f]  # local device panel + browser proxy
//	<tunn> down                                      # restore PAC and remove service
//	<tunn> status [--json]           # is the node daemon running?
//	<tunn> logs [-f] [-n N]          # show / follow the node daemon's log
//	<tunn> disconnect                # stop and remove the node install
//
// `tunn dial` is exec'd by OpenSSH as the `ProxyCommand`; it is a byte pipe and
// must print nothing on stdout of its own. In the background it runs `tunn
// sync`, which refreshes the client binary, the managed ssh config block and
// the agent skill from the relay.
//
// Environment: TUNN_SSH (ssh command, default "ssh"), TUNN_CACHE (cache dir,
// default ~/.cache/tunn.sh), TUNN_STATE (state dir, default
// ~/.local/state/tunn.sh), TUNN_DATA (data dir, default
// ~/.local/share/tunn.sh), TUNN_SHELL (default for --shell).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/webproxy"
)

// Exit codes.
const (
	exitErr   = 1
	exitUsage = 2
)

func main() {
	sanitizeStartupProxyEnv()
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// sanitizeStartupProxyEnv strips HTTP_PROXY/HTTPS_PROXY/ALL_PROXY variables
// pointing at tunn's own local proxy ports before any subcommand or
// http.DefaultTransport call runs, preventing self-proxy deadlock loops.
func sanitizeStartupProxyEnv() []string {
	ports := []int{webproxy.DefaultPort, exit.DefaultMixedPort}
	if st, ok, err := loadUpState(upStatePath()); err == nil && ok && st.Port > 0 {
		ports = append(ports, st.Port, upExitPort(st.Port))
	}
	return env.SanitizeSelfProxyEnv(ports...)
}

// run is the whole of main without the os.Exit: it dispatches one subcommand
// and returns the process exit code, so a test can drive the top-level dispatch
// — including `help`/`-h`/`--help`, which print usage to stdout and exit 0 —
// in-process.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usageTo(stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		usageTo(stdout)
		return 0
	case "connect":
		return runConnect(args[1:], stderr)
	case "install":
		return runInstall(args[1:], stderr)
	case "dial":
		return runDial(args[1:], stderr)
	case "status":
		return statusCmd(args[1:], stdout, stderr)
	case "logs":
		return logsCmd(context.Background(), args[1:], stdout, stderr)
	case "disconnect":
		return disconnectCmd(args[1:], stderr)
	case "_sync":
		return runSync(args[1:], stderr)
	case "_refresh-ssh-config":
		return runRefreshSSHConfig(args[1:], stderr)
	case "netcheck":
		return runNetcheck(args[1:], stdout, stderr)
	case "ping":
		return runPing(args[1:], stdout, stderr)
	case "up":
		return runUp(args[1:], stdout, stderr)
	case "down":
		return runDown(args[1:], stderr)
	case "_up":
		return runUpDaemon(args[1:], stderr)
	case "_daemon", "daemon":
		return runDaemon(args[1:], stderr)
	case "_ssh443":
		return runSSH443Bridge(args[1:], stderr)
	case "_signal":
		return runSignal(args[1:], stderr)
	case "version", "-version", "--version":
		runVersion(stdout)
		return 0
	default:
		usageTo(stderr)
		return exitUsage
	}
}

// The usage lines, shared by usageTo and each subcommand's flag.Usage so the two
// can never drift. Every subcommand that takes --relay defaults it to "tunn.sh",
// so it is always shown as optional.
const (
	usageConnect    = "tunn connect [--relay <host[:port]>] [-f|--foreground] [--peer-relay=false] [--shell '<cmd>']"
	usageInstall    = "tunn install [--relay <host[:port]>]"
	usageDial       = "tunn dial [--relay <host[:port]>] <target> [port]"
	usageStatus     = "tunn status [--json]"
	usageLogs       = "tunn logs [-f] [-n N]"
	usageDisconnect = "tunn disconnect"
	usageNetcheck   = "tunn netcheck [--relay <host[:port]>] [--json]"
	usagePing       = "tunn ping [--relay <host[:port]>] [--count N] [--bw] [--json] <node>"
	usageUp         = "tunn up [--port 22879] [--relay <host[:port]>] [-f|--foreground] [--no-open]"
	usageDown       = "tunn down"
	usageVersion    = "tunn version"

	usageSync             = "tunn _sync [--relay <host[:port]>] [--cache <dir>] [--state <dir>]"
	usageRefreshSSHConfig = "tunn _refresh-ssh-config [--relay <host[:port]>]"
	usageSSH443           = "tunn _ssh443 [-i identity]... <ws|wss>://host[:port]"
	usageSignal           = "tunn _signal [--relay <host[:port]>] [--sock <path>] [--idle <dur>] [--warm]"
	usageUpInternal       = "tunn _up [--port 22879] [--relay <host[:port]>] [--log <path>]"
	usageDaemonInternal   = "tunn _daemon [--relay <host[:port]>] [--peer-relay=false] [--shell '<cmd>']"
)

// usageTo writes the usage block, so a test can assert it without exiting.
func usageTo(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	for _, line := range []string{
		usageConnect, usageInstall, usageDial, usageStatus, usageLogs,
		usageDisconnect, usageNetcheck, usagePing, usageUp, usageDown,
		usageVersion,
	} {
		fmt.Fprintln(w, "  "+line)
	}
	fmt.Fprintln(w, "normally started via: ssh tunn.sh connect | sh")
}

// newFlagSet builds a subcommand's flag set with a clean usage block: it parses
// with flag.ContinueOnError (so an invalid flag returns an error instead of
// calling os.Exit), writes diagnostics to stderr, and installs a Usage that
// prints usageLine followed by each flag in the cmd/tunn.sh --flag style.
func newFlagSet(name, usageLine string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: %s\n", usageLine)
		first := true
		fs.VisitAll(func(f *flag.Flag) {
			if first {
				fmt.Fprintln(stderr)
				first = false
			}
			arg, usage := flag.UnquoteUsage(f)
			dash := "--"
			if len(f.Name) == 1 {
				dash = "-"
			}
			fmt.Fprintf(stderr, "  %s%s", dash, f.Name)
			if arg != "" {
				fmt.Fprintf(stderr, " %s", arg)
			}
			fmt.Fprintf(stderr, "\n    \t%s", usage)
			if f.DefValue != "" {
				fmt.Fprintf(stderr, " (default %q)", f.DefValue)
			}
			fmt.Fprintln(stderr)
		})
	}
	return fs
}

// parseFlags parses args with fs and returns the exit code the caller should
// return, or -1 when parsing succeeded and the caller should continue.
// flag.Parse has already written the error and the usage block to fs's output;
// -h/--help is a clean exit 0 and any other parse error is a usage error (2).
func parseFlags(fs *flag.FlagSet, args []string) int {
	err := fs.Parse(args)
	switch {
	case err == nil:
		return -1
	case errors.Is(err, flag.ErrHelp):
		return 0
	default:
		return exitUsage
	}
}

// runVersion prints a stable identification line. It is the pre-flight smoke
// check the updater runs against a freshly downloaded binary (`tmp version`)
// before replacing $cache/tunn, so it must stay side-effect free and always
// succeed on a healthy build.
func runVersion(w io.Writer) {
	fmt.Fprintln(w, buildinfo.String("tunn"))
}
