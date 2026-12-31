// Command tunn.sh is the central SSH service of the tunn.sh mesh: machines
// dial out to it, rooms are managed in its Wish TUI, and `ssh -J` traffic
// to nodes is relayed end-to-end encrypted.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/server"
)

var (
	errUsage   = errors.New("usage")
	errVersion = errors.New("version")
)

func parseConfig(args []string, getenv func(string) string, stderr io.Writer) (server.Config, error) {
	fs := flag.NewFlagSet("tunn.sh", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		addr      = fs.String("addr", ":2222", "TCP address to listen on")
		rooms     = fs.String("rooms", "", "directory of room-<id>.json files (required unless TUNN_REDIS_URL is set)")
		key       = fs.String("key", "", "SSH host private key file (required unless TUNN_HOST_KEY is set; generated if absent)")
		client    = fs.String("client", defaultClient(), "the `tunn` client binary handed to nodes by `connect`")
		clients   = fs.String("clients", "", "directory of tunn client binaries named tunn-<os>-<arch>, manifest.json, or SHA256SUMS (overrides --client)")
		dlBaseURL = fs.String("dl-base-url", getenv("TUNN_DL_BASE_URL"), "HTTPS base URL for tunn client binary downloads (env: TUNN_DL_BASE_URL; empty = serve local binaries or default in manifest-only mode)")
		public    = fs.String("public", "", `how clients reach this server: "tunn.sh" or "host:port" (default: 127.0.0.1:<addr port>)`)

		webAddr          = fs.String("web-addr", "", `tunn.sh HTTP/WebSocket listen address, e.g. ":8080" ("" = off)`)
		appURL           = fs.String("app-url", server.DefaultAppURL, "the mobile app URL pairing links point to")
		execUpstreamsRaw = fs.String("exec-upstreams", getenv("TUNN_EXEC_UPSTREAMS"), `JSON map of SSH username to upstream origin string (shorthand: caps=["oidc","touch"]) or object {"url":"...","caps":[...],"issuer":"..."}, e.g. {"ops":"http://127.0.0.1:8090","amp":{"url":"http://127.0.0.1:8091","caps":["amp"]}} (env: TUNN_EXEC_UPSTREAMS; "" = off)`)
		oidcIssuersRaw   = fs.String("oidc-issuers", getenv("TUNN_OIDC_ISSUERS"), `JSON map of canonical external OIDC issuer URL to {"jwks_uri":"...","required_claims":[...],"ttl":"4h"} (env: TUNN_OIDC_ISSUERS; "" = off)`)
		relayURL         = fs.String("relay-url", server.DefaultRelayURL, "how the mobile app reaches --web-addr (put in pairing links when not the default)")
		webOrigins       = fs.String("web-origins", "", "comma-separated page origins allowed on the relay (default: --app-url's origin)")
		webIP            = fs.String("web-ip-header", "", `trusted proxy header with the client IP, e.g. "X-Real-IP"`)
		sshProxyProtocol = fs.Bool("ssh-proxy-protocol", false, "honour the HAProxy PROXY protocol header on the SSH listener (when behind a proxy that sends one)")

		edgeAddr   = fs.String("edge-addr", "", `this edge's private inter-edge HOST:PORT, bound and advertised verbatim, or "auto" for this host's single ULA IPv6 address (fc00::/7) on :7443; never a wildcard, needs TUNN_REDIS_URL ("" = no listener)`)
		edgeRegion = fs.String("edge-region", "", `this edge's region, shown on the nodes whose tunnel it holds, e.g. "sin"; used with TUNN_REDIS_URL only ("" = none shown)`)

		stunAddr     = fs.String("stun-addr", "", `UDP address of the optional STUN server for the direct path, e.g. "203.0.113.7:3478" ("" = off)`)
		metricsAddr  = fs.String("metrics-addr", getenv("TUNN_METRICS_ADDR"), `HTTP listen address for Prometheus /metrics (env: TUNN_METRICS_ADDR; "" = off)`)
		exposeDomain = fs.String("expose-domain", getenv("TUNN_EXPOSE_DOMAIN"), `dedicated public domain for ssh -R web expose, e.g. "expose.example.com" (env: TUNN_EXPOSE_DOMAIN; "" = off)`)

		nodeRate    = fs.Int("node-rate", mesh.DefaultNodeRate, fmt.Sprintf("bytes per second a node's relayed data streams (ssh -J) may move in aggregate, both directions together, after a %d byte burst (0 = no limit)", mesh.DefaultNodeBurst))
		showVersion = fs.Bool("version", false, "print build version and exit")
	)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: tunn.sh (--rooms DIR | TUNN_REDIS_URL) (--key FILE | TUNN_HOST_KEY) [--addr :2222] [--public HOST[:PORT]] [--client PATH] [--clients DIR] [--web-addr :8080 …]")
		fmt.Fprintln(stderr, "       tunn.sh --version")
		fmt.Fprintln(stderr)
		fs.VisitAll(func(f *flag.Flag) {
			name, usage := flag.UnquoteUsage(f)
			fmt.Fprintf(stderr, "  --%s", f.Name)
			if name != "" {
				fmt.Fprintf(stderr, " %s", name)
			}
			fmt.Fprintf(stderr, "\n    \t%s", usage)
			if f.DefValue != "" && f.DefValue != "false" {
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
	if *showVersion {
		return server.Config{}, errVersion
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

	execUpstreams, err := parseExecUpstreams(*execUpstreamsRaw)
	if err != nil {
		return server.Config{}, err
	}
	oidcIssuers, err := parseOIDCIssuers(*oidcIssuersRaw)
	if err != nil {
		return server.Config{}, err
	}

	return server.Config{
		Addr:             *addr,
		HostKeyPath:      *key,
		HostKeyPEM:       []byte(hostKeyPEM),
		RoomsDir:         *rooms,
		RedisURL:         redisURL,
		ClientPath:       *client,
		ClientsDir:       *clients,
		DownloadBaseURL:  *dlBaseURL,
		Public:           *public,
		WebAddr:          *webAddr,
		AppURL:           *appURL,
		ExecUpstreams:    execUpstreams,
		OIDCIssuers:      oidcIssuers,
		RelayURL:         *relayURL,
		WebOrigins:       splitList(*webOrigins),
		WebIPHeader:      *webIP,
		SSHProxyProtocol: *sshProxyProtocol,
		EdgeAddr:         *edgeAddr,
		EdgeRegion:       *edgeRegion,
		NodeRate:         *nodeRate,
		STUNAddr:         *stunAddr,
		MetricsAddr:      *metricsAddr,
		ExposeDomain:     strings.Trim(strings.ToLower(strings.TrimSpace(*exposeDomain)), "."),
	}, nil
}

func newLogger(getenv func(string) string, w io.Writer) (*slog.Logger, error) {
	if w == nil {
		w = os.Stderr
	}
	rawLevel := strings.TrimSpace(getenv("TUNN_LOG_LEVEL"))
	var level slog.Level
	switch strings.ToLower(rawLevel) {
	case "", "info":
		level = slog.LevelInfo
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return nil, fmt.Errorf("invalid TUNN_LOG_LEVEL %q (want debug, info, warn, or error)", rawLevel)
	}

	opts := &slog.HandlerOptions{Level: level}
	rawFormat := strings.TrimSpace(getenv("TUNN_LOG_FORMAT"))
	var handler slog.Handler
	switch strings.ToLower(rawFormat) {
	case "", "text":
		handler = slog.NewTextHandler(w, opts)
	case "json":
		handler = slog.NewJSONHandler(w, opts)
	default:
		return nil, fmt.Errorf("invalid TUNN_LOG_FORMAT %q (want text or json)", rawFormat)
	}
	return slog.New(handler), nil
}

func runVersion(w io.Writer) {
	fmt.Fprintln(w, buildinfo.String("tunn.sh"))
}

func main() {
	cfg, err := parseConfig(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		if errors.Is(err, errVersion) {
			runVersion(os.Stdout)
			os.Exit(0)
		}
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		logger, logErr := newLogger(os.Getenv, os.Stderr)
		if logErr != nil {
			fmt.Fprintf(os.Stderr, "tunn.sh: %v\n", logErr)
			os.Exit(2)
		}
		logger.Error("invalid config", "err", err)
		os.Exit(1)
	}

	logger, err := newLogger(os.Getenv, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tunn.sh: %v\n", err)
		os.Exit(2)
	}
	slog.SetDefault(logger)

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
			slog.Error("mkdir failed", "dir", d, "err", err)
			os.Exit(1)
		}
	}

	srv, err := server.New(cfg)
	if err != nil {
		slog.Error("startup failed", "err", err)
		os.Exit(1)
	}
	for _, w := range srv.Mesh.Store.Warnings() {
		slog.Warn("store warning", "warning", w)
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
	attrs := []any{
		"addr", cfg.Addr,
		"public", cfg.Public,
		"rooms", roomsDesc,
		"key", hostKeyDesc,
		"live", srv.Live,
		"tui", srv.Public.SSH(),
	}
	if cfg.ClientsDir != "" {
		attrs = append(attrs, "clients", cfg.ClientsDir)
	} else {
		attrs = append(attrs, "client", cfg.ClientPath)
	}
	if srv.DownloadBaseURL != "" {
		attrs = append(attrs, "dl_base_url", srv.DownloadBaseURL)
	}
	if srv.InterEdge != nil {
		attrs = append(attrs, "inter_edge", srv.EdgeAddr)
	} else {
		attrs = append(attrs, "inter_edge", "off")
	}
	if srv.StunAddr != "" {
		attrs = append(attrs, "stun", srv.StunAddr)
	}
	if srv.Web != nil {
		attrs = append(attrs, "web_addr", cfg.WebAddr, "app_url", cfg.AppURL, "relay_url", cfg.RelayURL)
	}
	if srv.Metrics != nil {
		attrs = append(attrs, "metrics_addr", cfg.MetricsAddr)
	}
	if srv.ExposeDomain != "" {
		attrs = append(attrs, "expose_domain", srv.ExposeDomain)
	}
	if oidcIssuers := srv.ExternalOIDCIssuers(); len(oidcIssuers) > 0 {
		attrs = append(attrs, "oidc_issuers", strings.Join(oidcIssuers, ","))
	}
	slog.Info("tunn.sh listening", attrs...)
	if srv.Web != nil {
		go func() {
			if err := srv.Web.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("relay server failed", "addr", cfg.WebAddr, "err", err)
				os.Exit(1)
			}
		}()
	}
	if srv.Metrics != nil {
		go func() {
			if err := srv.Metrics.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("metrics server failed", "addr", cfg.MetricsAddr, "err", err)
				os.Exit(1)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServeSSH() }()
	select {
	case err := <-served:
		slog.Error("ssh server failed", "err", err)
		os.Exit(1)
	case <-ctx.Done():
	}
	stop() // a second signal is not caught: it ends the process at once
	srv.Drain()
}

func parseExecUpstreams(raw string) (map[string]server.ExecUpstreamSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("--exec-upstreams: invalid JSON: %w", err)
	}
	if m == nil {
		return nil, errors.New("--exec-upstreams: expected JSON object")
	}
	if len(m) == 0 {
		return nil, nil
	}

	users := make([]string, 0, len(m))
	for user := range m {
		users = append(users, user)
	}
	sort.Strings(users)

	out := make(map[string]server.ExecUpstreamSpec, len(m))
	for _, user := range users {
		val := bytes.TrimSpace(m[user])
		if len(val) == 0 {
			return nil, fmt.Errorf("--exec-upstreams: %q: empty value", user)
		}
		switch val[0] {
		case '"':
			var u string
			if err := json.Unmarshal(val, &u); err != nil {
				return nil, fmt.Errorf("--exec-upstreams: %q: invalid URL string: %w", user, err)
			}
			if u == "" {
				return nil, fmt.Errorf("--exec-upstreams: %q: url is required", user)
			}
			out[user] = server.ExecUpstreamSpec{
				URL:  u,
				Caps: []string{server.ExecCapOIDC, server.ExecCapTouch},
			}
		case '{':
			var obj struct {
				URL    string   `json:"url"`
				Caps   []string `json:"caps"`
				Issuer string   `json:"issuer"`
			}
			dec := json.NewDecoder(bytes.NewReader(val))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&obj); err != nil {
				return nil, fmt.Errorf("--exec-upstreams: %q: %w", user, err)
			}
			if err := dec.Decode(&struct{}{}); err != io.EOF {
				return nil, fmt.Errorf("--exec-upstreams: %q: unexpected trailing data", user)
			}
			if obj.URL == "" {
				return nil, fmt.Errorf("--exec-upstreams: %q: url is required", user)
			}
			var seen map[string]bool
			if len(obj.Caps) == 0 {
				obj.Caps = nil
			} else {
				seen = make(map[string]bool, len(obj.Caps))
				for _, c := range obj.Caps {
					switch c {
					case server.ExecCapTouch, server.ExecCapAmp, server.ExecCapOIDC:
					default:
						return nil, fmt.Errorf("--exec-upstreams: %q: unknown cap %q", user, c)
					}
					if seen[c] {
						return nil, fmt.Errorf("--exec-upstreams: %q: duplicate cap %q", user, c)
					}
					seen[c] = true
				}
				if seen[server.ExecCapTouch] && !seen[server.ExecCapOIDC] {
					return nil, fmt.Errorf("--exec-upstreams: %q: cap %q requires cap %q", user, server.ExecCapTouch, server.ExecCapOIDC)
				}
			}
			var issuer string
			if strings.TrimSpace(obj.Issuer) != "" {
				if !seen[server.ExecCapOIDC] {
					return nil, fmt.Errorf("--exec-upstreams: %q: issuer requires cap %q", user, server.ExecCapOIDC)
				}
				var err error
				issuer, err = server.ValidateOIDCIssuer(obj.Issuer)
				if err != nil {
					return nil, fmt.Errorf("--exec-upstreams: %q: %w", user, err)
				}
			}
			out[user] = server.ExecUpstreamSpec{
				URL:    obj.URL,
				Caps:   obj.Caps,
				Issuer: issuer,
			}
		default:
			return nil, fmt.Errorf("--exec-upstreams: %q: expected URL string or object", user)
		}
	}
	return out, nil
}

func parseOIDCIssuers(raw string) (map[string]server.ExternalOIDCIssuerSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("--oidc-issuers: invalid JSON: %w", err)
	}
	if m == nil {
		return nil, errors.New("--oidc-issuers: expected JSON object")
	}
	if len(m) == 0 {
		return nil, nil
	}

	issuers := make([]string, 0, len(m))
	for iss := range m {
		issuers = append(issuers, iss)
	}
	sort.Strings(issuers)

	out := make(map[string]server.ExternalOIDCIssuerSpec, len(m))
	for _, rawIssuer := range issuers {
		val := bytes.TrimSpace(m[rawIssuer])
		if len(val) == 0 || val[0] != '{' {
			return nil, fmt.Errorf("--oidc-issuers: %q: expected JSON object", rawIssuer)
		}
		var spec server.ExternalOIDCIssuerSpec
		dec := json.NewDecoder(bytes.NewReader(val))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&spec); err != nil {
			return nil, fmt.Errorf("--oidc-issuers: %q: %w", rawIssuer, err)
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return nil, fmt.Errorf("--oidc-issuers: %q: unexpected trailing data", rawIssuer)
		}
		canon, normSpec, err := server.ValidateExternalOIDCIssuer(rawIssuer, spec)
		if err != nil {
			return nil, fmt.Errorf("--oidc-issuers: %q: %w", rawIssuer, err)
		}
		if _, dup := out[canon]; dup {
			return nil, fmt.Errorf("--oidc-issuers: %q: duplicate canonical issuer %q", rawIssuer, canon)
		}
		out[canon] = normSpec
	}
	return out, nil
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
