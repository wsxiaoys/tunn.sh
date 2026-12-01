package usersvc

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The goldens below are the exact bytes the pre-refactor renderers
// (internal/node/systemdUnit, internal/node/launchdPlist,
// cmd/tunn/systemdWebUnit, cmd/tunn/launchdWebPlist) produced for these specs.
// They pin the extraction to zero rendering change — path, env order, quoting,
// restart policy and XML escaping included.
const wantSystemdNode = `[Unit]
Description=tunn (tunn.sh node)
After=network-online.target

[Service]
Environment="PATH=/usr/bin:/bin"
Environment="TUNN_CACHE=/cache/tunn.sh"
Environment="TUNN_SSH=ssh"
ExecStart="/cache/tunn" "daemon" "--relay" "tunn.sh"
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`

const wantLaunchdNode = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>sh.tunn.client</string>
  <key>ProgramArguments</key><array>
    <string>/cache/tunn</string>
    <string>daemon</string>
    <string>--relay</string>
    <string>tunn.sh</string>
  </array>
  <key>EnvironmentVariables</key><dict>
    <key>PATH</key><string>/usr/bin:/bin</string>
    <key>TUNN_CACHE</key><string>/cache/tunn.sh</string>
    <key>TUNN_SSH</key><string>ssh</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>StandardOutPath</key><string>/state/daemon.log</string>
  <key>StandardErrorPath</key><string>/state/daemon.log</string>
</dict></plist>
`

const wantSystemdWeb = `[Unit]
Description=tunn web (caller browser proxy)
After=network-online.target

[Service]
Environment="PATH=/usr/bin"
Environment="TUNN_STATE=/s"
ExecStart="/opt/tunn" "_web" "--port" "22879" "--relay" "tunn.sh"
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`

const wantLaunchdWeb = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>sh.tunn.web</string>
  <key>ProgramArguments</key><array>
    <string>/opt/tunn</string>
    <string>_web</string>
    <string>--port</string>
    <string>22879</string>
    <string>--relay</string>
    <string>tunn.sh</string>
  </array>
  <key>EnvironmentVariables</key><dict>
    <key>PATH</key><string>/usr/bin</string>
    <key>TUNN_STATE</key><string>/s</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>StandardOutPath</key><string>/s/web.log</string>
  <key>StandardErrorPath</key><string>/s/web.log</string>
</dict></plist>
`

// nodeSpec / webSpec are the two services the tree installs: the node daemon
// (`tunn connect`) and the caller web proxy (`tunn web on`).
func nodeSpec() Spec {
	return Spec{
		Description: "tunn (tunn.sh node)",
		UnitName:    "tunn",
		LaunchLabel: "sh.tunn.client",
		Argv:        []string{"/cache/tunn", "daemon", "--relay", "tunn.sh"},
		Env:         map[string]string{"TUNN_SSH": "ssh", "TUNN_CACHE": "/cache/tunn.sh", "PATH": "/usr/bin:/bin"},
		LogPath:     "/state/daemon.log",
	}
}

func webSpec() Spec {
	return Spec{
		Description: "tunn web (caller browser proxy)",
		UnitName:    "tunn-web",
		LaunchLabel: "sh.tunn.web",
		Argv:        []string{"/opt/tunn", "_web", "--port", "22879", "--relay", "tunn.sh"},
		Env:         map[string]string{"TUNN_STATE": "/s", "PATH": "/usr/bin"},
		LogPath:     "/s/web.log",
	}
}

func TestRenderSystemdGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec Spec
		want string
	}{
		{"node", nodeSpec(), wantSystemdNode},
		{"web", webSpec(), wantSystemdWeb},
	} {
		if got := RenderSystemd(tc.spec); got != tc.want {
			t.Errorf("RenderSystemd(%s) =\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
}

func TestRenderLaunchdGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec Spec
		want string
	}{
		{"node", nodeSpec(), wantLaunchdNode},
		{"web", webSpec(), wantLaunchdWeb},
	} {
		if got := RenderLaunchd(tc.spec); got != tc.want {
			t.Errorf("RenderLaunchd(%s) =\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
}

// systemd specifiers ("%") and variable expansion ("$") in an ExecStart word or
// an env value must reach the process verbatim, and words are double-quoted.
func TestRenderSystemdQuotesAndEscapes(t *testing.T) {
	spec := nodeSpec()
	spec.Argv = []string{"/cache/tunn", "daemon", "--shell", `herdr --session "a b"`, "echo $HOME 100%"}
	spec.Env = map[string]string{"PATH": "/usr/bin:/bin", "TUNN_SSH": "echo $HOME 100%"}
	unit := RenderSystemd(spec)
	for _, want := range []string{
		`Environment="TUNN_SSH=echo $$HOME 100%%"`,
		`ExecStart="/cache/tunn" "daemon" "--shell" "herdr --session \"a b\"" "echo $$HOME 100%%"`,
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q:\n%s", want, unit)
		}
	}
}

// The unit is rendered from a map, so its env block must come out sorted (and
// therefore identical between two installs of the same inputs).
func TestRenderSystemdEnvSorted(t *testing.T) {
	first := nodeSpec()
	first.Env = map[string]string{"B": "2", "A": "1", "C": "3"}
	second := nodeSpec()
	second.Env = map[string]string{"C": "3", "B": "2", "A": "1"}
	a, b := RenderSystemd(first), RenderSystemd(second)
	if a != b {
		t.Fatalf("env insertion order changed the unit:\n%s\nvs\n%s", a, b)
	}
	if got := strings.Index(a, `Environment="A=1"`); got < 0 ||
		!(got < strings.Index(a, `Environment="B=2"`) && strings.Index(a, `Environment="B=2"`) < strings.Index(a, `Environment="C=3"`)) {
		t.Fatalf("env not sorted:\n%s", a)
	}
}

// AlwaysKeepAlive swaps both policies: systemd Restart=always, launchd
// KeepAlive=true (the unconditional form, with no SuccessfulExit exception).
func TestAlwaysKeepAliveVariants(t *testing.T) {
	spec := nodeSpec()
	spec.AlwaysKeepAlive = true
	unit := RenderSystemd(spec)
	if !strings.Contains(unit, "\nRestart=always\n") || strings.Contains(unit, "Restart=on-failure") {
		t.Errorf("systemd restart policy = %q", unit)
	}
	plist := RenderLaunchd(spec)
	if !strings.Contains(plist, "<key>KeepAlive</key><true/>") || strings.Contains(plist, "SuccessfulExit") {
		t.Errorf("launchd keepalive = %q", plist)
	}
}

// XML metacharacters in an argument, an env key/value and the log path are
// escaped, so a value can never break out of its element.
func TestRenderLaunchdEscapesXML(t *testing.T) {
	spec := webSpec()
	spec.Argv = []string{"/opt/tunn", `--shell`, `a&b<c>d"e'f`}
	spec.Env = map[string]string{"A&B": `x<y>"z`}
	spec.LogPath = `/s/web&log`
	plist := RenderLaunchd(spec)
	for _, want := range []string{
		"<string>a&amp;b&lt;c&gt;d&#34;e&#39;f</string>",
		"<key>A&amp;B</key><string>x&lt;y&gt;&#34;z</string>",
		"<key>StandardOutPath</key><string>/s/web&amp;log</string>",
		"<key>StandardErrorPath</key><string>/s/web&amp;log</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q:\n%s", want, plist)
		}
	}
}

// The unit/plist paths are the per-platform conventions both callers and
// `tunn status` look for.
func TestPaths(t *testing.T) {
	if got, want := UnitPath("/home/u", "tunn"), "/home/u/.config/systemd/user/tunn.service"; got != want {
		t.Errorf("UnitPath = %q, want %q", got, want)
	}
	if got, want := PlistPath("/Users/u", "sh.tunn.web"), "/Users/u/Library/LaunchAgents/sh.tunn.web.plist"; got != want {
		t.Errorf("PlistPath = %q, want %q", got, want)
	}
}

// fakeRun records service-manager verbs and answers them from a per-command
// table (anything unlisted succeeds), so no test ever starts a real service
// manager.
type fakeRun struct {
	calls []string
	fail  map[string]error
}

func (f *fakeRun) run(name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, cmd)
	if err := f.fail[cmd]; err != nil {
		return []byte("fake: " + cmd), err
	}
	return nil, nil
}

// The reachability probes are exactly the side-effect-free queries: `systemctl
// --user show-environment` and `launchctl print gui/<uid>`, whose failure means
// no user manager / no GUI domain (and so no unit must be written).
func TestReachabilityProbes(t *testing.T) {
	ok := &fakeRun{}
	if !SystemdReachable(ok.run) {
		t.Error("SystemdReachable = false on a working runner")
	}
	if !LaunchdReachable(ok.run) {
		t.Error("LaunchdReachable = false on a working runner")
	}
	want := []string{"systemctl --user show-environment", "launchctl print " + LaunchdDomain()}
	if !reflect.DeepEqual(ok.calls, want) {
		t.Errorf("probes ran %v, want %v", ok.calls, want)
	}

	dead := &fakeRun{fail: map[string]error{
		"systemctl --user show-environment":  os.ErrNotExist,
		"launchctl print " + LaunchdDomain(): os.ErrNotExist,
	}}
	if SystemdReachable(dead.run) {
		t.Error("SystemdReachable = true with no user bus")
	}
	if LaunchdReachable(dead.run) {
		t.Error("LaunchdReachable = true with no GUI domain")
	}
}

func TestInstallSystemdFirstInstall(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	var log strings.Builder
	path, err := InstallSystemd(home, nodeSpec(), Options{Run: run.run, Log: &log, KeepUnchanged: true})
	if err != nil {
		t.Fatalf("InstallSystemd: %v", err)
	}
	if want := UnitPath(home, "tunn"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if want := []string{"systemctl --user daemon-reload", "systemctl --user enable --now tunn"}; !reflect.DeepEqual(run.calls, want) {
		t.Errorf("calls = %v, want %v", run.calls, want)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantSystemdNode {
		t.Errorf("unit on disk =\n%s\nwant\n%s", got, wantSystemdNode)
	}
	if log.String() != "" {
		t.Errorf("a first install must not note an unchanged unit: %q", log.String())
	}
}

// With KeepUnchanged an identical unit is left entirely alone — no write, no
// verb — which is what makes `tunn connect` re-installs unable to cycle a node.
func TestInstallSystemdUnchangedKeptInPlace(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	var log strings.Builder
	opt := Options{Run: run.run, Log: &log, KeepUnchanged: true}
	if _, err := InstallSystemd(home, nodeSpec(), opt); err != nil {
		t.Fatal(err)
	}
	run.calls = nil
	if _, err := InstallSystemd(home, nodeSpec(), opt); err != nil {
		t.Fatalf("re-install: %v", err)
	}
	if len(run.calls) != 0 {
		t.Errorf("unchanged unit ran %v", run.calls)
	}
	if !strings.Contains(log.String(), "unit unchanged; not restarting") {
		t.Errorf("missing the unchanged note: %q", log.String())
	}
}

// Without KeepUnchanged an identical unit is still rewritten and re-enabled,
// which is the `tunn web on` contract.
func TestInstallSystemdUnchangedRewritten(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	opt := Options{Run: run.run}
	if _, err := InstallSystemd(home, webSpec(), opt); err != nil {
		t.Fatal(err)
	}
	run.calls = nil
	if _, err := InstallSystemd(home, webSpec(), opt); err != nil {
		t.Fatal(err)
	}
	if want := []string{"systemctl --user daemon-reload", "systemctl --user enable --now tunn-web"}; !reflect.DeepEqual(run.calls, want) {
		t.Errorf("calls = %v, want %v", run.calls, want)
	}
}

// A changed unit under a running service is never restarted synchronously (that
// would stop the service carrying the installing session): it is warned about
// and handed to the detached hook, whose script runs the service manager's own
// restart verb after the delay.
func TestInstallSystemdChangedDetached(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	var log strings.Builder
	var detached []string
	warned := 0
	opt := Options{
		Run:           run.run,
		Log:           &log,
		KeepUnchanged: true,
		Detach:        func(script string) error { detached = append(detached, script); return nil },
		RestartDelay:  2,
		Warn:          func() { warned++ },
	}
	if err := os.MkdirAll(filepath.Dir(UnitPath(home, "tunn")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(UnitPath(home, "tunn"), []byte("old unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallSystemd(home, nodeSpec(), opt); err != nil {
		t.Fatalf("InstallSystemd: %v", err)
	}
	if want := []string{"systemctl --user daemon-reload"}; !reflect.DeepEqual(run.calls, want) {
		t.Errorf("calls = %v, want %v (no synchronous enable/restart)", run.calls, want)
	}
	if want := []string{"sleep 2; 'systemctl' '--user' 'restart' 'tunn'"}; !reflect.DeepEqual(detached, want) {
		t.Errorf("detached = %v, want %v", detached, want)
	}
	if warned != 1 {
		t.Errorf("warned %d times, want 1", warned)
	}
	got, err := os.ReadFile(UnitPath(home, "tunn"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantSystemdNode {
		t.Errorf("unit on disk =\n%s\nwant the regenerated unit\n%s", got, wantSystemdNode)
	}
}

func TestInstallLaunchdFirstInstall(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	path, err := InstallLaunchd(home, nodeSpec(), Options{Run: run.run, KeepUnchanged: true})
	if err != nil {
		t.Fatalf("InstallLaunchd: %v", err)
	}
	if want := PlistPath(home, "sh.tunn.client"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	want := []string{
		"launchctl bootout " + LaunchdDomain() + "/sh.tunn.client",
		"launchctl bootstrap " + LaunchdDomain() + " " + path,
	}
	if !reflect.DeepEqual(run.calls, want) {
		t.Errorf("calls = %v, want %v", run.calls, want)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantLaunchdNode {
		t.Errorf("plist on disk =\n%s\nwant\n%s", got, wantLaunchdNode)
	}
}

// A changed plist is handed to the detached hook: the whole bootout →
// bootstrap → kickstart -k sequence (including the kill) runs there, after the
// delay.
func TestInstallLaunchdChangedDetached(t *testing.T) {
	home := t.TempDir()
	run := &fakeRun{}
	var detached []string
	warned := 0
	opt := Options{
		Run:           run.run,
		KeepUnchanged: true,
		Detach:        func(script string) error { detached = append(detached, script); return nil },
		RestartDelay:  2,
		Warn:          func() { warned++ },
	}
	if err := os.MkdirAll(filepath.Dir(PlistPath(home, "sh.tunn.client")), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(PlistPath(home, "sh.tunn.client"), []byte("<old plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallLaunchd(home, nodeSpec(), opt); err != nil {
		t.Fatalf("InstallLaunchd: %v", err)
	}
	if len(run.calls) != 0 {
		t.Errorf("changed plist ran %v inline", run.calls)
	}
	if len(detached) != 1 {
		t.Fatalf("detached = %v, want exactly one", detached)
	}
	for _, want := range []string{"sleep 2", "launchctl bootout", "launchctl bootstrap", "launchctl kickstart -k"} {
		if !strings.Contains(detached[0], want) {
			t.Errorf("detached script missing %q:\n%s", want, detached[0])
		}
	}
	if warned != 1 {
		t.Errorf("warned %d times, want 1", warned)
	}
}

// The synchronous loader retries the bootstrap while launchd reports the old
// job is still going away, then reports the last failure.
func TestInstallLaunchdRetriesBootstrap(t *testing.T) {
	home := t.TempDir()
	opt := Options{Run: nil}
	attempts := 0
	run := func(name string, args ...string) ([]byte, error) {
		if name == "launchctl" && len(args) > 0 && args[0] == "bootstrap" {
			attempts++
			if attempts == 1 {
				return []byte("Bootstrap failed: 5: Input/output error"), os.ErrInvalid
			}
		}
		return nil, nil
	}
	opt.Run = run
	path, err := InstallLaunchd(home, webSpec(), opt)
	if err != nil {
		t.Fatalf("InstallLaunchd: %v", err)
	}
	if attempts != 2 {
		t.Errorf("bootstrap attempts = %d, want 2", attempts)
	}
	if !FileExists(path) {
		t.Errorf("plist %s not written", path)
	}
}

func TestUninstallSystemd(t *testing.T) {
	t.Run("reachable", func(t *testing.T) {
		home := t.TempDir()
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{}
		actions, err := UninstallSystemd(home, "tunn", run.run)
		if err != nil {
			t.Fatalf("UninstallSystemd: %v", err)
		}
		want := []string{
			"systemctl --user show-environment",
			"systemctl --user disable --now tunn",
			"systemctl --user show-environment",
			"systemctl --user daemon-reload",
		}
		if !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if wantActions := []string{"stopped and disabled tunn.service", "removed " + path, "reloaded the systemd user manager"}; !reflect.DeepEqual(actions, wantActions) {
			t.Errorf("actions = %v, want %v", actions, wantActions)
		}
		if FileExists(path) {
			t.Error("unit file still present")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		home := t.TempDir()
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{fail: map[string]error{"systemctl --user show-environment": os.ErrNotExist}}
		actions, err := UninstallSystemd(home, "tunn", run.run)
		if err != nil {
			t.Fatalf("UninstallSystemd: %v", err)
		}
		for _, c := range run.calls {
			if c != "systemctl --user show-environment" {
				t.Errorf("unreachable systemd ran %q", c)
			}
		}
		if want := []string{"removed " + path}; !reflect.DeepEqual(actions, want) {
			t.Errorf("actions = %v, want %v", actions, want)
		}
	})

	t.Run("absent", func(t *testing.T) {
		run := &fakeRun{}
		actions, err := UninstallSystemd(t.TempDir(), "tunn", run.run)
		if err != nil || actions != nil || len(run.calls) != 0 {
			t.Errorf("UninstallSystemd with nothing installed = %v, %v, %v", actions, err, run.calls)
		}
	})
}

func TestUninstallLaunchd(t *testing.T) {
	t.Run("reachable", func(t *testing.T) {
		home := t.TempDir()
		path := PlistPath(home, "sh.tunn.client")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{}
		actions, err := UninstallLaunchd(home, "sh.tunn.client", run.run)
		if err != nil {
			t.Fatalf("UninstallLaunchd: %v", err)
		}
		job := LaunchdDomain() + "/sh.tunn.client"
		want := []string{"launchctl print " + LaunchdDomain(), "launchctl bootout " + job}
		if !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if wantActions := []string{"booted out " + job, "removed " + path}; !reflect.DeepEqual(actions, wantActions) {
			t.Errorf("actions = %v, want %v", actions, wantActions)
		}
		if FileExists(path) {
			t.Error("plist still present")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		home := t.TempDir()
		path := PlistPath(home, "sh.tunn.client")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{fail: map[string]error{"launchctl print " + LaunchdDomain(): os.ErrNotExist}}
		actions, err := UninstallLaunchd(home, "sh.tunn.client", run.run)
		if err != nil {
			t.Fatalf("UninstallLaunchd: %v", err)
		}
		if want := []string{"removed " + path}; !reflect.DeepEqual(actions, want) {
			t.Errorf("actions = %v, want %v", actions, want)
		}
		if FileExists(path) {
			t.Error("plist still present")
		}
	})

	t.Run("absent", func(t *testing.T) {
		run := &fakeRun{}
		actions, err := UninstallLaunchd(t.TempDir(), "sh.tunn.client", run.run)
		if err != nil || actions != nil || len(run.calls) != 0 {
			t.Errorf("UninstallLaunchd with nothing installed = %v, %v, %v", actions, err, run.calls)
		}
	})
}
