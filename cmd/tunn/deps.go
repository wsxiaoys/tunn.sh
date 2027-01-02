package main

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

// upExitPort returns the loopback port for the local mixed exit proxy, which
// is always panel port + 1.
func upExitPort(port int) int { return port + 1 }

// daemonDeps holds optional dependency overrides for daemonSupervisor and
// upRuntime. Nil/zero fields fall back to appDeps (and production defaults)
// via resolve().
type daemonDeps struct {
	RunNode           func(ctx context.Context, cfg node.Config) error
	RunSignal         func(ctx context.Context, cfg cli.SignalProxyConfig) error
	NewProxyHandler   func(cfg webproxy.Config, next http.Handler) (*webproxy.Handler, error)
	NewExitServer     func(cfg exit.MixedConfig) (*exit.MixedServer, error)
	ExitListenAddr    func(port int) string
	ExitDial          func(relay string, logw io.Writer) exit.DialFunc
	NodeDialer        func(relay string, logw io.Writer, onBypassIP func(netip.Addr)) exitdial.NodeDialer
	FetchRoomInfo     func(ctx context.Context, relay string) (roomInfo, error)
	LocalNodeName     func() string
	ApplyPAC          func(pacURL, statePath string) (sysproxy.ApplyResult, error)
	RestorePAC        func(statePath string) ([]string, []string, error)
	LoadPACState      func(statePath string) (sysproxy.State, bool, error)
	PingRun           func(ctx context.Context, relay, target string, logw io.Writer) (ping.PingResult, error)
	ExposeStart       exposeStarter
	ExposeNetmon      func(ctx context.Context) (<-chan netmon.Change, func())
	ExtStart          extProcessStarter
	ExtStopGrace      time.Duration
	ExtInitialBackoff time.Duration
	ExtHTTPClient     *http.Client
	ExtQuietCheck     time.Duration
	NodeStopTimeout   time.Duration
	RefreshInstall    func(cfg node.Config, spec usersvc.Spec)
	UninstallService  func(cfg node.Config) ([]string, error)
	ExecSelf          func(argv0 string, argv []string, envv []string) error
	ReapChildren      func(timeout time.Duration)
}

func (d daemonDeps) resolve() daemonDeps {
	def := appDeps.Daemon
	if d.RunNode == nil {
		if def.RunNode != nil {
			d.RunNode = def.RunNode
		} else {
			d.RunNode = node.Run
		}
	}
	if d.RunSignal == nil {
		if def.RunSignal != nil {
			d.RunSignal = def.RunSignal
		} else {
			d.RunSignal = cli.RunSignalProxyPersistent
		}
	}
	if d.NewProxyHandler == nil {
		if def.NewProxyHandler != nil {
			d.NewProxyHandler = def.NewProxyHandler
		} else {
			d.NewProxyHandler = webproxy.NewHandler
		}
	}
	if d.NewExitServer == nil {
		if def.NewExitServer != nil {
			d.NewExitServer = def.NewExitServer
		} else {
			d.NewExitServer = exit.NewMixedServer
		}
	}
	if d.ExitListenAddr == nil {
		if def.ExitListenAddr != nil {
			d.ExitListenAddr = def.ExitListenAddr
		} else {
			d.ExitListenAddr = defaultExitListenAddr
		}
	}
	if d.ExitDial == nil {
		d.ExitDial = def.ExitDial
	}
	if d.NodeDialer == nil {
		if def.NodeDialer != nil {
			d.NodeDialer = def.NodeDialer
		} else {
			d.NodeDialer = newDesktopNodeDialer
		}
	}
	if d.FetchRoomInfo == nil {
		if def.FetchRoomInfo != nil {
			d.FetchRoomInfo = def.FetchRoomInfo
		} else {
			d.FetchRoomInfo = fetchRoomInfo
		}
	}
	if d.LocalNodeName == nil {
		if def.LocalNodeName != nil {
			d.LocalNodeName = def.LocalNodeName
		} else {
			d.LocalNodeName = defaultLocalNodeName
		}
	}
	if d.ApplyPAC == nil {
		if def.ApplyPAC != nil {
			d.ApplyPAC = def.ApplyPAC
		} else {
			d.ApplyPAC = sysproxy.ApplyPAC
		}
	}
	if d.RestorePAC == nil {
		if def.RestorePAC != nil {
			d.RestorePAC = def.RestorePAC
		} else {
			d.RestorePAC = sysproxy.RestorePAC
		}
	}
	if d.LoadPACState == nil {
		if def.LoadPACState != nil {
			d.LoadPACState = def.LoadPACState
		} else {
			d.LoadPACState = sysproxy.LoadState
		}
	}
	if d.PingRun == nil {
		if def.PingRun != nil {
			d.PingRun = def.PingRun
		} else {
			d.PingRun = runInProcessPing
		}
	}
	if d.ExposeStart == nil {
		d.ExposeStart = def.ExposeStart
	}
	if d.ExposeNetmon == nil {
		d.ExposeNetmon = def.ExposeNetmon
	}
	if d.ExtStart == nil {
		d.ExtStart = def.ExtStart
	}
	if d.ExtStopGrace <= 0 {
		d.ExtStopGrace = def.ExtStopGrace
	}
	if d.ExtInitialBackoff <= 0 {
		d.ExtInitialBackoff = def.ExtInitialBackoff
	}
	if d.ExtHTTPClient == nil {
		d.ExtHTTPClient = def.ExtHTTPClient
	}
	if d.ExtQuietCheck <= 0 {
		d.ExtQuietCheck = def.ExtQuietCheck
	}
	if d.NodeStopTimeout <= 0 {
		if def.NodeStopTimeout > 0 {
			d.NodeStopTimeout = def.NodeStopTimeout
		} else {
			d.NodeStopTimeout = 5 * time.Second
		}
	}
	if d.RefreshInstall == nil {
		if def.RefreshInstall != nil {
			d.RefreshInstall = def.RefreshInstall
		} else {
			d.RefreshInstall = node.RefreshInstall
		}
	}
	if d.UninstallService == nil {
		if def.UninstallService != nil {
			d.UninstallService = def.UninstallService
		} else {
			d.UninstallService = node.UninstallService
		}
	}
	if d.ExecSelf == nil {
		if def.ExecSelf != nil {
			d.ExecSelf = def.ExecSelf
		} else {
			d.ExecSelf = node.ExecSelf
		}
	}
	if d.ReapChildren == nil {
		if def.ReapChildren != nil {
			d.ReapChildren = def.ReapChildren
		} else {
			d.ReapChildren = node.ReapChildren
		}
	}
	return d
}

// exitSignerDeps holds OS/process dependencies for desktop SSH exit-signer
// discovery (`ssh -G` + ssh-agent + env/home lookup).
type exitSignerDeps struct {
	RunSSHG   func(ctx context.Context, relay string) ([]byte, error)
	DialAgent func(ctx context.Context, addr string) (io.ReadWriteCloser, error)
	UserHome  func() (string, error)
	Getenv    func(string) string
}

func defaultExitSignerDeps() exitSignerDeps {
	return exitSignerDeps{
		UserHome: os.UserHomeDir,
		Getenv:   os.Getenv,
	}
}

func (d exitSignerDeps) resolve() exitSignerDeps {
	def := defaultExitSignerDeps()
	if d.UserHome == nil {
		d.UserHome = def.UserHome
	}
	if d.Getenv == nil {
		d.Getenv = def.Getenv
	}
	return d
}

// cliDeps holds the canonical OS/runtime dependencies for cmd/tunn CLI
// subcommands and default daemon dependencies. Production runs use
// defaultCLIDeps(); tests override fields via a scoped copy restored on
// t.Cleanup, or inject daemonDeps/exitSignerDeps directly.
type cliDeps struct {
	GOOS              string
	DefaultPort       int
	Executable        func() (string, error)
	DetachConsole     func()
	BindForegroundJob func()
	LookPath          func(file string) (string, error)

	ChooseSetup       func(initial prefs.Prefs, ctx setupContext) (prefs.Prefs, bool, bool, error)
	StarGitHubRepo    func(ctx context.Context) error
	InstallDaemon     func(cfg node.Config, bin string) (node.InstallResult, error)
	DisconnectNode    func(cfg node.Config) ([]string, error)
	EnrollNode        func(ctx context.Context, cfg node.Config, opts node.EnrollOptions) (node.EnrollResult, error)
	SelfEnrollNode    func(ctx context.Context, cfg node.Config, opts node.SelfEnrollOptions) (node.EnrollResult, bool, error)
	FetchRoom         func(ctx context.Context, sshCmd []string, relay string) (string, error)
	WarmSignal        func(ctx context.Context, relay string) error
	RunJournalctl     func(ctx context.Context, args []string, stdout, stderr io.Writer) error
	ProbeUp           func(addr string) bool
	WaitUpReady       func(addr string, timeout time.Duration) error
	FetchUpStatus     func(addr string) ([]byte, bool)
	OpenBrowser       func(rawURL string) error
	IsHeadless        func() bool
	InWindowsUserPath func(dir string) bool

	ExposeInitialWait         time.Duration
	ExposeForegroundStart     exposeStarter
	ExposeForegroundSignalCtx func() (context.Context, context.CancelFunc)
	FetchRoomExposes          func(ctx context.Context, relay string) ([]exposeRoomRoute, error)

	SyncRelay               func(ctx context.Context, relay, platform string) (relaySyncInfo, error)
	OpenRelayDownloadStream func(ctx context.Context, relay, cmd string) (io.ReadCloser, error)
	ExtHTTPClient           *http.Client
	ExtPreflight            func(ctx context.Context, path string) error
	ExtSupportsSetup        func(ctx context.Context, binPath string) bool
	RunExtSetupInteractive  func(ctx context.Context, binPath string, envv []string) error
	RunExtSetupShell        func(ctx context.Context, binPath, shellVal string, envv []string, stderr io.Writer) (extSetupShellResult, error)
	IsInteractiveTTY        func() bool

	Daemon     daemonDeps
	ExitSigner exitSignerDeps
}

func defaultExposeForegroundSignalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func defaultCLIDeps() cliDeps {
	return cliDeps{
		GOOS:                      runtime.GOOS,
		DefaultPort:               webproxy.DefaultPort,
		Executable:                os.Executable,
		DetachConsole:             detachUpConsole,
		BindForegroundJob:         bindForegroundJobObject,
		LookPath:                  exec.LookPath,
		ChooseSetup:               ChooseSetup,
		StarGitHubRepo:            defaultStarGitHubRepo,
		InstallDaemon:             node.InstallDaemon,
		DisconnectNode:            node.Disconnect,
		EnrollNode:                node.Enroll,
		SelfEnrollNode:            node.SelfEnroll,
		FetchRoom:                 fetchRoomID,
		WarmSignal:                cli.WarmSignal,
		RunJournalctl:             defaultRunJournalctl,
		ProbeUp:                   probeUp,
		WaitUpReady:               waitUpReady,
		FetchUpStatus:             fetchUpStatus,
		OpenBrowser:               openBrowser,
		IsHeadless:                isHeadlessEnv,
		InWindowsUserPath:         inWindowsUserPath,
		ExposeInitialWait:         5 * time.Second,
		ExposeForegroundSignalCtx: defaultExposeForegroundSignalCtx,
		FetchRoomExposes:          defaultFetchRoomExposes,
		Daemon: daemonDeps{
			RunNode:          node.Run,
			RunSignal:        cli.RunSignalProxyPersistent,
			NewProxyHandler:  webproxy.NewHandler,
			NodeDialer:       newDesktopNodeDialer,
			NewExitServer:    exit.NewMixedServer,
			ExitListenAddr:   defaultExitListenAddr,
			LocalNodeName:    defaultLocalNodeName,
			ApplyPAC:         sysproxy.ApplyPAC,
			RestorePAC:       sysproxy.RestorePAC,
			LoadPACState:     sysproxy.LoadState,
			PingRun:          runInProcessPing,
			NodeStopTimeout:  5 * time.Second,
			RefreshInstall:   node.RefreshInstall,
			UninstallService: node.UninstallService,
			ExecSelf:         node.ExecSelf,
			ReapChildren:     node.ReapChildren,
		},
		ExitSigner: defaultExitSignerDeps(),
	}
}

func (c cliDeps) effectiveGOOS() string {
	if c.GOOS != "" {
		return c.GOOS
	}
	return runtime.GOOS
}

func (c cliDeps) effectiveDefaultPort() int {
	if c.DefaultPort != 0 {
		return c.DefaultPort
	}
	return webproxy.DefaultPort
}

func (c cliDeps) effectiveExecutable() func() (string, error) {
	if c.Executable != nil {
		return c.Executable
	}
	return os.Executable
}

func (c cliDeps) effectiveDisconnectNode() func(node.Config) ([]string, error) {
	if c.DisconnectNode != nil {
		return c.DisconnectNode
	}
	return node.Disconnect
}

func (c cliDeps) isWindowsSystemDaemon() bool {
	return c.effectiveGOOS() == "windows" && node.IsSystemTask(env.StateDir())
}

// appDeps is the single process-wide dependency bundle for cmd/tunn.
var appDeps cliDeps

func init() {
	appDeps = defaultCLIDeps()
}
