package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/netcheck"
	"tunn.sh/internal/ssh443/sshresolve"
)

// runNetcheck is `tunn netcheck`: a standalone local network check (NAT class,
// mapped endpoint, local host candidates, relay RTT/region). It writes to
// stdout (not a dial pipe), so it may print freely.
func runNetcheck(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("netcheck", usageNetcheck, stderr)
	relay := fs.String("relay", netcheck.DefaultRelay, "tunn.sh relay address (host or host:port)")
	jsonOut := fs.Bool("json", false, "print the result as one JSON object")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageNetcheck)
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res := netcheck.Run(ctx, netcheck.Config{Relay: *relay})
	if *jsonOut {
		if err := res.WriteJSON(stdout); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: netcheck:", err)
			return exitErr
		}
		return 0
	}
	res.WriteHuman(stdout)
	return 0
}

// runPing is `tunn ping`: an active diagnostic that measures every route to a
// node — LAN direct (host), WAN hole punch (srflx), in-room Peer Relay (via
// <R>) and the Central Relay — independently, then prints a side-by-side
// comparison and a verdict. It writes to stdout (not a dial pipe), so it may
// print freely.
func runPing(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("ping", usagePing, stderr)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	count := fs.Int("count", 5, "echo probes per route")
	bw := fs.Bool("bw", false, "also measure bounded upload/download throughput per route")
	jsonOut := fs.Bool("json", false, "print the result as one JSON object")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(stderr, "usage: "+usagePing)
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sshCmd := sshresolve.ResolveTargetSSH(ctx, strings.Fields(os.Getenv("TUNN_SSH")), rest[0])
	res, err := ping.Ping(ctx, ping.PingConfig{
		Relay:  *relay,
		Target: rest[0],
		Cache:  device.NewFileStore(env.CacheDir()),
		Count:  *count,
		Bw:     *bw,
		Log:    stderr,
		Transport: cli.NewTransport(cli.TransportConfig{
			Relay:  *relay,
			Target: rest[0],
			Port:   "22",
			SSH:    sshCmd,
		}),
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: ping:", err)
		return exitErr
	}
	if *jsonOut {
		if err := res.WriteJSON(stdout); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: ping:", err)
			return exitErr
		}
		return 0
	}
	res.WriteHuman(stdout)
	return 0
}
