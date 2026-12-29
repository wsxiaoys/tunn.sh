package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
)

// upExitPort returns the loopback port for the local mixed exit proxy, which
// is always panel port + 1.
func upExitPort(port int) int { return port + 1 }

// daemonDeps holds optional dependency overrides for daemonSupervisor and
// upRuntime. Nil/zero fields fall back to appDeps (and production defaults)
// via resolve().
type daemonDeps struct {
	GOOS            string
	DefaultPort     int
	Executable      func() (string, error)
	RunNode         func(ctx context.Context, cfg node.Config) error
	RunSignal       func(ctx context.Context, cfg cli.SignalProxyConfig) error
	NewProxyHandler func(cfg webproxy.Config, next http.Handler) (*webproxy.Handler, error)
	NewExitServer   func(cfg exit.MixedConfig) (*exit.MixedServer, error)
	ExitListenAddr  func(port int) string
	ExitDial        func(relay string, logw io.Writer) exit.DialFunc
	FetchRoomInfo   func(ctx context.Context, relay string) (roomInfo, error)
	LocalNodeName   func() string
	ApplyPAC        func(pacURL, statePath string) (sysproxy.ApplyResult, error)
	RestorePAC      func(statePath string) ([]string, []string, error)
	LoadPACState    func(statePath string) (sysproxy.State, bool, error)
	PingRun         func(ctx context.Context, relay, target string, logw io.Writer) (ping.PingResult, error)
	ExposeStart     exposeStarter
	ExposeNetmon    func(ctx context.Context) (<-chan netmon.Change, func())
}

func (d daemonDeps) resolve() daemonDeps {
	def := appDeps.Daemon
	if d.GOOS == "" {
		if def.GOOS != "" {
			d.GOOS = def.GOOS
		} else if appDeps.GOOS != "" {
			d.GOOS = appDeps.GOOS
		} else {
			d.GOOS = runtime.GOOS
		}
	}
	if d.DefaultPort == 0 {
		if def.DefaultPort != 0 {
			d.DefaultPort = def.DefaultPort
		} else if appDeps.DefaultPort != 0 {
			d.DefaultPort = appDeps.DefaultPort
		} else {
			d.DefaultPort = webproxy.DefaultPort
		}
	}
	if d.Executable == nil {
		if def.Executable != nil {
			d.Executable = def.Executable
		} else if appDeps.Executable != nil {
			d.Executable = appDeps.Executable
		} else {
			d.Executable = os.Executable
		}
	}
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
	if d.FetchRoomInfo == nil {
		if def.FetchRoomInfo != nil {
			d.FetchRoomInfo = def.FetchRoomInfo
		} else {
			goos := d.GOOS
			d.FetchRoomInfo = func(ctx context.Context, relay string) (roomInfo, error) {
				return fetchRoomInfoFor(ctx, goos, relay)
			}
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
	return d
}

func (d daemonDeps) isWindowsSystemDaemon() bool {
	return d.GOOS == "windows" && node.IsSystemTask(env.StateDir())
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

	ChooseShell       func(current string) (string, bool, error)
	ChooseSetup       func(initial prefs.Prefs, ctx setupContext) (prefs.Prefs, bool, bool, error)
	InstallDaemon     func(cfg node.Config, bin string) (node.InstallResult, error)
	EnrollNode        func(ctx context.Context, cfg node.Config, opts node.EnrollOptions) (node.EnrollResult, error)
	FetchRoom         func(ctx context.Context, sshCmd []string, relay string) (string, error)
	WarmSignal        func(ctx context.Context, relay string) error
	RunJournalctl     func(ctx context.Context, args []string, stdout, stderr io.Writer) error
	ProbeUp           func(addr string) bool
	WaitUpReady       func(addr string, timeout time.Duration) error
	FetchUpStatus     func(addr string) ([]byte, bool)
	OpenBrowser       func(rawURL string) error
	IsHeadless        func() bool
	InWindowsUserPath func(dir string) bool

	Daemon     daemonDeps
	ExitSigner exitSignerDeps
}

func defaultCLIDeps() cliDeps {
	return cliDeps{
		GOOS:              runtime.GOOS,
		DefaultPort:       webproxy.DefaultPort,
		Executable:        os.Executable,
		DetachConsole:     detachUpConsole,
		BindForegroundJob: bindForegroundJobObject,
		LookPath:          exec.LookPath,
		ChooseShell:       ChooseShell,
		ChooseSetup:       ChooseSetup,
		InstallDaemon:     node.InstallDaemon,
		EnrollNode:        node.Enroll,
		FetchRoom:         fetchRoomID,
		WarmSignal:        cli.WarmSignal,
		RunJournalctl:     defaultRunJournalctl,
		ProbeUp:           probeUp,
		WaitUpReady:       waitUpReady,
		FetchUpStatus:     fetchUpStatus,
		OpenBrowser:       openBrowser,
		IsHeadless:        isHeadlessEnv,
		InWindowsUserPath: inWindowsUserPath,
		Daemon: daemonDeps{
			RunNode:         node.Run,
			RunSignal:       cli.RunSignalProxyPersistent,
			NewProxyHandler: webproxy.NewHandler,
			NewExitServer:   exit.NewMixedServer,
			ExitListenAddr:  defaultExitListenAddr,
			LocalNodeName:   defaultLocalNodeName,
			ApplyPAC:        sysproxy.ApplyPAC,
			RestorePAC:      sysproxy.RestorePAC,
			LoadPACState:    sysproxy.LoadState,
			PingRun:         runInProcessPing,
		},
		ExitSigner: defaultExitSignerDeps(),
	}
}

func (c cliDeps) isWindowsSystemDaemon() bool {
	return c.GOOS == "windows" && node.IsSystemTask(env.StateDir())
}

// appDeps is the single process-wide dependency bundle for cmd/tunn.
var appDeps cliDeps

func init() {
	appDeps = defaultCLIDeps()
}
