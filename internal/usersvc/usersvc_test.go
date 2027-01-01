package usersvc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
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
// (`tunn connect`) and the device runtime (`tunn up`).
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// KeepChildren=false (default) omits KillMode=process and AbandonProcessGroup;
// KeepChildren=true emits both so user muxers and SSH child processes survive
// service restarts.
func TestKeepChildrenVariants(t *testing.T) {
	t.Parallel()
	base := nodeSpec()
	if unit := RenderSystemd(base); strings.Contains(unit, "KillMode=process") {
		t.Errorf("KeepChildren=false systemd unit unexpectedly contains KillMode=process:\n%s", unit)
	}
	if plist := RenderLaunchd(base); strings.Contains(plist, "AbandonProcessGroup") {
		t.Errorf("KeepChildren=false launchd plist unexpectedly contains AbandonProcessGroup:\n%s", plist)
	}

	keep := nodeSpec()
	keep.KeepChildren = true
	if unit := RenderSystemd(keep); !strings.Contains(unit, "\nKillMode=process\n") {
		t.Errorf("KeepChildren=true systemd unit missing KillMode=process:\n%s", unit)
	}
	if plist := RenderLaunchd(keep); !strings.Contains(plist, "  <key>AbandonProcessGroup</key><true/>\n") {
		t.Errorf("KeepChildren=true launchd plist missing AbandonProcessGroup:\n%s", plist)
	}
}

// XML metacharacters in an argument, an env key/value and the log path are
// escaped, so a value can never break out of its element.
func TestRenderLaunchdEscapesXML(t *testing.T) {
	t.Parallel()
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

// The unit/plist/task XML paths are the per-platform conventions both callers
// and `tunn status` look for.
func TestPaths(t *testing.T) {
	t.Parallel()
	if got, want := filepath.ToSlash(UnitPath("/home/u", "tunn")), "/home/u/.config/systemd/user/tunn.service"; got != want {
		t.Errorf("UnitPath = %q, want %q", got, want)
	}
	if got, want := filepath.ToSlash(PlistPath("/Users/u", "sh.tunn.web")), "/Users/u/Library/LaunchAgents/sh.tunn.web.plist"; got != want {
		t.Errorf("PlistPath = %q, want %q", got, want)
	}
	if got, want := filepath.ToSlash(TaskXMLPath("/state/tunn.sh", "tunn-web")), "/state/tunn.sh/tunn-web.task.xml"; got != want {
		t.Errorf("TaskXMLPath = %q, want %q", got, want)
	}
}

// fakeRun records service-manager verbs and answers them from a per-command
// table (anything unlisted succeeds), so no test ever starts a real service
// manager.
type fakeRun struct {
	calls   []string
	fail    map[string]error
	failOut map[string]string
	out     map[string]string
}

func (f *fakeRun) run(name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, cmd)
	if err := f.fail[cmd]; err != nil {
		if s, ok := f.failOut[cmd]; ok {
			return []byte(s), err
		}
		return []byte("fake: " + cmd), err
	}
	if s, ok := f.out[cmd]; ok {
		return []byte(s), nil
	}
	return nil, nil
}

// The reachability probes are exactly the side-effect-free queries: `systemctl
// --user show-environment` and `launchctl print gui/<uid>`, whose failure means
// no user manager / no GUI domain (and so no unit must be written).
func TestReachabilityProbes(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
// which is the `tunn up` contract.
func TestInstallSystemdUnchangedRewritten(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestInstallLaunchd(t *testing.T) {
	prevRetry := launchdRetry
	launchdRetry = 0
	t.Cleanup(func() { launchdRetry = prevRetry })

	t.Run("first install removes plist when load fails", func(t *testing.T) {
		home := t.TempDir()
		spec := nodeSpec()
		path := PlistPath(home, spec.LaunchLabel)
		run := &fakeRun{fail: map[string]error{
			"launchctl bootstrap " + LaunchdDomain() + " " + path: os.ErrPermission,
		}}
		if _, err := InstallLaunchd(home, spec, Options{Run: run.run}); err == nil {
			t.Fatal("expected error when launchctl bootstrap fails")
		}
		if FileExists(path) {
			t.Errorf("failed first install left stale plist at %s", path)
		}
	})

	t.Run("existing plist preserved when load fails", func(t *testing.T) {
		home := t.TempDir()
		spec := nodeSpec()
		path := PlistPath(home, spec.LaunchLabel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("<old plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{fail: map[string]error{
			"launchctl bootstrap " + LaunchdDomain() + " " + path: os.ErrPermission,
		}}
		if _, err := InstallLaunchd(home, spec, Options{Run: run.run}); err == nil {
			t.Fatal("expected error when launchctl bootstrap fails")
		}
		if !FileExists(path) {
			t.Errorf("failed re-install deleted pre-existing plist at %s", path)
		}
	})
}

func TestUninstallSystemd(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

	t.Run("unloaded", func(t *testing.T) {
		home := t.TempDir()
		path := PlistPath(home, "sh.tunn.client")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		job := LaunchdDomain() + "/sh.tunn.client"
		run := &fakeRun{fail: map[string]error{
			"launchctl bootout " + job: os.ErrNotExist,
			"launchctl print " + job:   os.ErrNotExist,
		}}
		actions, err := UninstallLaunchd(home, "sh.tunn.client", run.run)
		if err != nil {
			t.Fatalf("UninstallLaunchd: %v", err)
		}
		wantCalls := []string{
			"launchctl print " + LaunchdDomain(),
			"launchctl bootout " + job,
			"launchctl print " + job,
		}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Errorf("calls = %v, want %v", run.calls, wantCalls)
		}
		if wantActions := []string{"removed " + path}; !reflect.DeepEqual(actions, wantActions) {
			t.Errorf("actions = %v, want %v", actions, wantActions)
		}
		if FileExists(path) {
			t.Error("plist still present")
		}
	})

	t.Run("bootout error when still loaded", func(t *testing.T) {
		home := t.TempDir()
		path := PlistPath(home, "sh.tunn.client")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		job := LaunchdDomain() + "/sh.tunn.client"
		run := &fakeRun{fail: map[string]error{
			"launchctl bootout " + job: os.ErrPermission,
		}}
		actions, err := UninstallLaunchd(home, "sh.tunn.client", run.run)
		if err == nil {
			t.Fatal("expected error when bootout fails for a loaded job")
		}
		if !strings.Contains(err.Error(), "launchctl bootout "+job) {
			t.Errorf("err = %v, want bootout error", err)
		}
		wantCalls := []string{
			"launchctl print " + LaunchdDomain(),
			"launchctl bootout " + job,
			"launchctl print " + job,
		}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Errorf("calls = %v, want %v", run.calls, wantCalls)
		}
		if len(actions) != 0 {
			t.Errorf("actions = %v, want none", actions)
		}
		if !FileExists(path) {
			t.Error("plist removed despite bootout error on loaded job")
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

func decodeUTF16LEBOM(t *testing.T, b []byte) string {
	t.Helper()
	if len(b) < 2 || b[0] != 0xFF || b[1] != 0xFE {
		t.Fatalf("missing UTF-16 LE BOM: got prefix %x", b[:min(len(b), 4)])
	}
	body := b[2:]
	if len(body)%2 != 0 {
		t.Fatalf("odd UTF-16 LE byte length: %d", len(body))
	}
	u := make([]uint16, len(body)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(body[i*2:])
	}
	return string(utf16.Decode(u))
}

func TestSchtasksReachable(t *testing.T) {
	t.Parallel()
	ok := &fakeRun{}
	if !SchtasksReachable(ok.run) {
		t.Error("SchtasksReachable = false on a working runner")
	}
	if want := []string{"schtasks /?"}; !reflect.DeepEqual(ok.calls, want) {
		t.Errorf("probe ran %v, want %v", ok.calls, want)
	}

	dead := &fakeRun{fail: map[string]error{"schtasks /?": os.ErrNotExist}}
	if SchtasksReachable(dead.run) {
		t.Error("SchtasksReachable = true when schtasks fails")
	}
}

func TestRenderSchtasksXML(t *testing.T) {
	t.Parallel()
	spec := Spec{
		Description: "tunn web (caller browser proxy)",
		UnitName:    "tunn-web",
		Argv:        []string{`C:\Users\u\.cache\tunn.sh\tunn.exe`, "_web", "--port", "22879", "--relay", "tunn.sh", "--log", `C:\Users\u\.local\state\tunn.sh\web.log`},
	}
	raw := RenderSchtasksXML(spec, "S-1-5-21-100-200-300-1001")
	xml := decodeUTF16LEBOM(t, raw)

	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-16"?>`,
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">`,
		`<Description>tunn web (caller browser proxy)</Description>`,
		`<LogonTrigger>`,
		`<UserId>S-1-5-21-100-200-300-1001</UserId>`,
		`<LogonType>InteractiveToken</LogonType>`,
		`<RunLevel>LeastPrivilege</RunLevel>`,
		`<MultipleInstancesPolicy>StopExisting</MultipleInstancesPolicy>`,
		`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`,
		`<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>`,
		`<AllowHardTerminate>true</AllowHardTerminate>`,
		`<StartWhenAvailable>false</StartWhenAvailable>`,
		`<RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>`,
		`<AllowStartOnDemand>true</AllowStartOnDemand>`,
		`<Enabled>true</Enabled>`,
		`<Hidden>true</Hidden>`,
		`<RunOnlyIfIdle>false</RunOnlyIfIdle>`,
		`<WakeToRun>false</WakeToRun>`,
		`<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>`,
		`<Priority>7</Priority>`,
		`<Interval>PT1M</Interval>`,
		`<Count>999</Count>`,
		`<Command>C:\Users\u\.cache\tunn.sh\tunn.exe</Command>`,
		`<Arguments>_web --port 22879 --relay tunn.sh --log C:\Users\u\.local\state\tunn.sh\web.log</Arguments>`,
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("schtasks XML missing %q:\n%s", want, xml)
		}
	}
	if n := strings.Count(xml, "<UserId>S-1-5-21-100-200-300-1001</UserId>"); n != 2 {
		t.Errorf("expected UserId in both LogonTrigger and Principal, found %d", n)
	}
	for _, forbid := range []string{"<BootTrigger>", "<LogonType>S4U</LogonType>", "<RunLevel>HighestAvailable</RunLevel>"} {
		if strings.Contains(xml, forbid) {
			t.Errorf("session-level schtasks XML unexpectedly contains %q:\n%s", forbid, xml)
		}
	}
}

func TestRenderSchtasksXMLSystemBootS4U(t *testing.T) {
	t.Parallel()
	spec := Spec{
		Description: "tunn (tunn.sh node)",
		UnitName:    "tunn-node",
		Argv:        []string{`C:\Users\u\.cache\tunn.sh\tunn.exe`, "_daemon", "--relay", "tunn.sh", "--log", `C:\Users\u\.local\state\tunn.sh\daemon.log`},
		System:      true,
	}
	raw := RenderSchtasksXML(spec, "S-1-5-21-100-200-300-1001")
	xml := decodeUTF16LEBOM(t, raw)

	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-16"?>`,
		`<Description>tunn (tunn.sh node)</Description>`,
		`<BootTrigger>`,
		`<Enabled>true</Enabled>`,
		`</BootTrigger>`,
		`<UserId>S-1-5-21-100-200-300-1001</UserId>`,
		`<LogonType>S4U</LogonType>`,
		`<RunLevel>HighestAvailable</RunLevel>`,
		`<Command>C:\Users\u\.cache\tunn.sh\tunn.exe</Command>`,
		`<Arguments>_daemon --relay tunn.sh --log C:\Users\u\.local\state\tunn.sh\daemon.log</Arguments>`,
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("system schtasks XML missing %q:\n%s", want, xml)
		}
	}
	for _, forbid := range []string{"<LogonTrigger>", "<LogonType>InteractiveToken</LogonType>", "<RunLevel>LeastPrivilege</RunLevel>"} {
		if strings.Contains(xml, forbid) {
			t.Errorf("system schtasks XML unexpectedly contains %q:\n%s", forbid, xml)
		}
	}
	if n := strings.Count(xml, "<UserId>S-1-5-21-100-200-300-1001</UserId>"); n != 1 {
		t.Errorf("expected UserId only in Principal for BootTrigger task, found %d", n)
	}
}

func TestRenderSchtasksXMLQuotesAndEscapes(t *testing.T) {
	t.Parallel()
	spec := Spec{
		Description: `a&b<c>d"e'f`,
		UnitName:    "tunn-web",
		Argv: []string{
			`C:\Program Files\tunn.sh\tunn.exe`,
			"_web",
			"--log", `C:\Users\Jane Doe\state\web&log.txt`,
			"--note", `say "hi" \`,
		},
	}
	raw := RenderSchtasksXML(spec, `DOM\u&1`)
	xml := decodeUTF16LEBOM(t, raw)

	for _, want := range []string{
		`<Description>a&amp;b&lt;c&gt;d&#34;e&#39;f</Description>`,
		`<UserId>DOM\u&amp;1</UserId>`,
		`<Command>&#34;C:\Program Files\tunn.sh\tunn.exe&#34;</Command>`,
		`<Arguments>_web --log &#34;C:\Users\Jane Doe\state\web&amp;log.txt&#34; --note &#34;say \&#34;hi\&#34; \\&#34;</Arguments>`,
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("schtasks XML missing %q:\n%s", want, xml)
		}
	}
}

func TestRenderSchtasksXMLUnicodeAndEmptyArg(t *testing.T) {
	t.Parallel()
	spec := Spec{
		Description: "tunn web — 日本語 🚀",
		UnitName:    "tunn-web",
		Argv:        []string{`C:\Users\José\tunn.exe`, "_web", "--empty", "", "--log", `C:\Users\日本語\🚀\web.log`},
	}
	raw := RenderSchtasksXML(spec, "S-1-5-21-1")
	xml := decodeUTF16LEBOM(t, raw)

	for _, want := range []string{
		`<Description>tunn web — 日本語 🚀</Description>`,
		`<Command>C:\Users\José\tunn.exe</Command>`,
		`<Arguments>_web --empty &#34;&#34; --log C:\Users\日本語\🚀\web.log</Arguments>`,
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("schtasks XML missing %q:\n%s", want, xml)
		}
	}
}

func TestInstallSchtasks(t *testing.T) {
	prevWait := schtasksStopWait
	schtasksStopWait = 0
	t.Cleanup(func() { schtasksStopWait = prevWait })

	t.Run("first install", func(t *testing.T) {
		stateDir := t.TempDir()
		run := &fakeRun{}
		var log strings.Builder
		path, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), Options{Run: run.run, Log: &log})
		if err != nil {
			t.Fatalf("InstallSchtasks: %v", err)
		}
		if want := TaskXMLPath(stateDir, "tunn-web"); path != want {
			t.Errorf("path = %q, want %q", path, want)
		}
		wantCalls := []string{
			"schtasks /End /TN tunn-web",
			"schtasks /Create /TN tunn-web /XML " + path + " /F",
			"schtasks /Run /TN tunn-web",
		}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Errorf("calls = %v, want %v", run.calls, wantCalls)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, RenderSchtasksXML(webSpec(), "S-1-5-21-1")) {
			t.Error("XML on disk does not match RenderSchtasksXML")
		}
	})

	t.Run("KeepUnchanged skips identical XML", func(t *testing.T) {
		stateDir := t.TempDir()
		run := &fakeRun{}
		var log strings.Builder
		opt := Options{Run: run.run, Log: &log, KeepUnchanged: true}
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), opt); err != nil {
			t.Fatal(err)
		}
		run.calls = nil
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), opt); err != nil {
			t.Fatal(err)
		}
		if len(run.calls) != 0 {
			t.Errorf("unchanged task ran %v", run.calls)
		}
		if !strings.Contains(log.String(), "unit unchanged; not restarting") {
			t.Errorf("missing unchanged note: %q", log.String())
		}
	})

	t.Run("rewrites when KeepUnchanged is false", func(t *testing.T) {
		stateDir := t.TempDir()
		run := &fakeRun{}
		opt := Options{Run: run.run}
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), opt); err != nil {
			t.Fatal(err)
		}
		run.calls = nil
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), opt); err != nil {
			t.Fatal(err)
		}
		if len(run.calls) != 3 {
			t.Errorf("re-install ran %v, want 3 calls", run.calls)
		}
	})

	t.Run("first install removes XML when Create fails", func(t *testing.T) {
		stateDir := t.TempDir()
		path := TaskXMLPath(stateDir, "tunn-web")
		run := &fakeRun{fail: map[string]error{
			"schtasks /Create /TN tunn-web /XML " + path + " /F": os.ErrPermission,
		}}
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), Options{Run: run.run}); err == nil {
			t.Fatal("expected error when schtasks /Create fails")
		}
		if FileExists(path) {
			t.Errorf("failed first install left stale XML at %s", path)
		}
	})

	t.Run("RefreshOnly updates existing changed XML without End or Run", func(t *testing.T) {
		stateDir := t.TempDir()
		run := &fakeRun{}
		// Nothing on disk -> no-op.
		if p, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), Options{Run: run.run, RefreshOnly: true}); err != nil || p != "" || len(run.calls) != 0 {
			t.Fatalf("RefreshOnly absent = (%q, %v, %v), want empty", p, err, run.calls)
		}
		// Seed a stale XML on disk.
		path := TaskXMLPath(stateDir, "tunn-web")
		if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		var refreshed string
		gotPath, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(p string) { refreshed = p },
		})
		if err != nil {
			t.Fatalf("RefreshOnly changed: %v", err)
		}
		if gotPath != path || refreshed != path {
			t.Fatalf("RefreshOnly paths = (%q, %q), want %q", gotPath, refreshed, path)
		}
		wantCalls := []string{"schtasks /Create /TN tunn-web /XML " + path + " /F"}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Errorf("RefreshOnly calls = %v, want %v", run.calls, wantCalls)
		}
		// Unchanged -> no-op.
		run.calls = nil
		refreshed = ""
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", webSpec(), Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(p string) { refreshed = p },
		}); err != nil {
			t.Fatalf("RefreshOnly unchanged: %v", err)
		}
		if len(run.calls) != 0 || refreshed != "" {
			t.Errorf("RefreshOnly unchanged ran %v, refreshed=%q", run.calls, refreshed)
		}
	})
}

func TestUninstallSchtasks(t *testing.T) {
	t.Parallel()
	t.Run("reachable", func(t *testing.T) {
		stateDir := t.TempDir()
		path := TaskXMLPath(stateDir, "tunn-web")
		if err := os.WriteFile(path, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{}
		actions, err := UninstallSchtasks(stateDir, "tunn-web", run.run)
		if err != nil {
			t.Fatalf("UninstallSchtasks: %v", err)
		}
		wantCalls := []string{
			"schtasks /?",
			"schtasks /Query /TN tunn-web",
			"schtasks /End /TN tunn-web",
			"schtasks /Delete /TN tunn-web /F",
		}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Errorf("calls = %v, want %v", run.calls, wantCalls)
		}
		wantActions := []string{"deleted scheduled task tunn-web", "removed " + path}
		if !reflect.DeepEqual(actions, wantActions) {
			t.Errorf("actions = %v, want %v", actions, wantActions)
		}
		if FileExists(path) {
			t.Error("XML file still present")
		}
	})

	t.Run("task already deleted in scheduler", func(t *testing.T) {
		stateDir := t.TempDir()
		path := TaskXMLPath(stateDir, "tunn-web")
		if err := os.WriteFile(path, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{fail: map[string]error{"schtasks /Query /TN tunn-web": os.ErrNotExist}}
		actions, err := UninstallSchtasks(stateDir, "tunn-web", run.run)
		if err != nil {
			t.Fatalf("UninstallSchtasks: %v", err)
		}
		wantCalls := []string{"schtasks /?", "schtasks /Query /TN tunn-web"}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Errorf("calls = %v, want %v", run.calls, wantCalls)
		}
		if want := []string{"removed " + path}; !reflect.DeepEqual(actions, want) {
			t.Errorf("actions = %v, want %v", actions, want)
		}
		if FileExists(path) {
			t.Error("XML file still present")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		stateDir := t.TempDir()
		path := TaskXMLPath(stateDir, "tunn-web")
		if err := os.WriteFile(path, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{fail: map[string]error{"schtasks /?": os.ErrNotExist}}
		actions, err := UninstallSchtasks(stateDir, "tunn-web", run.run)
		if err != nil {
			t.Fatalf("UninstallSchtasks: %v", err)
		}
		if want := []string{"removed " + path}; !reflect.DeepEqual(actions, want) {
			t.Errorf("actions = %v, want %v", actions, want)
		}
		if FileExists(path) {
			t.Error("XML file still present")
		}
	})

	t.Run("absent", func(t *testing.T) {
		run := &fakeRun{}
		actions, err := UninstallSchtasks(t.TempDir(), "tunn-web", run.run)
		if err != nil || actions != nil || len(run.calls) != 0 {
			t.Errorf("UninstallSchtasks with nothing installed = %v, %v, %v", actions, err, run.calls)
		}
	})
}

func assertNoSudoCall(t *testing.T, calls []string) {
	t.Helper()
	for _, c := range calls {
		if strings.HasPrefix(c, "sudo ") || c == "sudo" {
			t.Errorf("unexpected sudo invocation: %q", c)
		}
	}
}

func TestEnsureLinger(t *testing.T) {
	t.Parallel()
	const probeCmd = "loginctl show-user testuser -p Linger"
	const enableCmd = "loginctl enable-linger testuser"

	t.Run("already enabled", func(t *testing.T) {
		run := &fakeRun{out: map[string]string{probeCmd: "Linger=yes\n"}}
		var log strings.Builder
		got := EnsureLinger(run.run, &log, "testuser")
		if got != LingerEnabled {
			t.Fatalf("EnsureLinger = %v, want LingerEnabled", got)
		}
		if want := []string{probeCmd}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if log.String() != "" {
			t.Errorf("unexpected log output: %q", log.String())
		}
		assertNoSudoCall(t, run.calls)
	})

	t.Run("disabled then enabled", func(t *testing.T) {
		run := &fakeRun{out: map[string]string{probeCmd: "Linger=no\n"}}
		var log strings.Builder
		got := EnsureLinger(run.run, &log, "testuser")
		if got != LingerEnabled {
			t.Fatalf("EnsureLinger = %v, want LingerEnabled", got)
		}
		if want := []string{probeCmd, enableCmd}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if log.String() != "" {
			t.Errorf("unexpected log output: %q", log.String())
		}
		assertNoSudoCall(t, run.calls)
	})

	t.Run("disabled and enable fails", func(t *testing.T) {
		run := &fakeRun{
			out:     map[string]string{probeCmd: "Linger=no\n"},
			fail:    map[string]error{enableCmd: os.ErrPermission},
			failOut: map[string]string{enableCmd: "Failed to enable linger: Access denied\n"},
		}
		var log strings.Builder
		got := EnsureLinger(run.run, &log, "testuser")
		if got != LingerDisabled {
			t.Fatalf("EnsureLinger = %v, want LingerDisabled", got)
		}
		if want := []string{probeCmd, enableCmd}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		out := log.String()
		if n := strings.Count(out, "\n"); n != 1 || !strings.HasSuffix(out, "\n") || strings.Contains(out, "\r") {
			t.Errorf("expected exactly one warning line, got %d newlines: %q", n, out)
		}
		if n := strings.Count(out, "sudo loginctl enable-linger testuser"); n != 1 {
			t.Errorf("warning should contain manual command once, got %d: %q", n, out)
		}
		if !strings.Contains(out, "stops when you log out and will not start at boot") {
			t.Errorf("warning missing consequence: %q", out)
		}
		if !strings.Contains(out, "Failed to enable linger: Access denied") {
			t.Errorf("warning missing sanitized error detail: %q", out)
		}
		assertNoSudoCall(t, run.calls)
	})

	t.Run("disabled and enable fails with nil log", func(t *testing.T) {
		run := &fakeRun{
			out:  map[string]string{probeCmd: "Linger=no\n"},
			fail: map[string]error{enableCmd: os.ErrPermission},
		}
		if got := EnsureLinger(run.run, nil, "testuser"); got != LingerDisabled {
			t.Fatalf("EnsureLinger = %v, want LingerDisabled", got)
		}
		assertNoSudoCall(t, run.calls)
	})

	t.Run("probe failure", func(t *testing.T) {
		run := &fakeRun{fail: map[string]error{probeCmd: os.ErrNotExist}}
		var log strings.Builder
		got := EnsureLinger(run.run, &log, "testuser")
		if got != LingerUnknown {
			t.Fatalf("EnsureLinger = %v, want LingerUnknown", got)
		}
		if want := []string{probeCmd}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if log.String() != "" {
			t.Errorf("unexpected log output: %q", log.String())
		}
		assertNoSudoCall(t, run.calls)
	})

	t.Run("unexpected probe output", func(t *testing.T) {
		for _, raw := range []string{"", "Linger=maybe\n", "NotLinger=yes\n", "Linger=yesno\n", "Linger=no_way\n"} {
			run := &fakeRun{out: map[string]string{probeCmd: raw}}
			var log strings.Builder
			got := EnsureLinger(run.run, &log, "testuser")
			if got != LingerUnknown {
				t.Errorf("EnsureLinger(%q) = %v, want LingerUnknown", raw, got)
			}
			if want := []string{probeCmd}; !reflect.DeepEqual(run.calls, want) {
				t.Errorf("EnsureLinger(%q) calls = %v, want %v", raw, run.calls, want)
			}
			if log.String() != "" {
				t.Errorf("EnsureLinger(%q) unexpected log output: %q", raw, log.String())
			}
			assertNoSudoCall(t, run.calls)
		}
	})

	t.Run("empty user", func(t *testing.T) {
		run := &fakeRun{}
		var log strings.Builder
		if got := EnsureLinger(run.run, &log, ""); got != LingerUnknown {
			t.Fatalf("EnsureLinger('') = %v, want LingerUnknown", got)
		}
		if len(run.calls) != 0 {
			t.Errorf("empty user ran %v", run.calls)
		}
		if log.String() != "" {
			t.Errorf("unexpected log output: %q", log.String())
		}
	})
}

func TestForceRestartUnchangedUnits(t *testing.T) {
	t.Parallel()

	t.Run("systemd_detached", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		if _, err := InstallSystemd(home, nodeSpec(), Options{Run: run.run, KeepUnchanged: true}); err != nil {
			t.Fatal(err)
		}
		run.calls = nil

		var log strings.Builder
		var detached []string
		warned := 0
		opt := Options{
			Run:           run.run,
			Log:           &log,
			KeepUnchanged: true,
			ForceRestart:  true,
			Detach:        func(s string) error { detached = append(detached, s); return nil },
			RestartDelay:  2,
			Warn:          func() { warned++ },
		}
		if _, err := InstallSystemd(home, nodeSpec(), opt); err != nil {
			t.Fatalf("InstallSystemd(ForceRestart): %v", err)
		}
		if want := []string{"systemctl --user daemon-reload"}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if warned != 1 {
			t.Errorf("warned = %d, want 1", warned)
		}
		if len(detached) != 1 || detached[0] != "sleep 2; 'systemctl' '--user' 'restart' 'tunn'" {
			t.Errorf("detached = %v, want restart script", detached)
		}
		if strings.Contains(log.String(), "unit unchanged") {
			t.Errorf("unexpected unchanged log: %q", log.String())
		}
	})

	t.Run("systemd_sync", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		if _, err := InstallSystemd(home, nodeSpec(), Options{Run: run.run, KeepUnchanged: true}); err != nil {
			t.Fatal(err)
		}
		run.calls = nil

		opt := Options{Run: run.run, KeepUnchanged: true, ForceRestart: true}
		if _, err := InstallSystemd(home, nodeSpec(), opt); err != nil {
			t.Fatalf("InstallSystemd(ForceRestart sync): %v", err)
		}
		want := []string{
			"systemctl --user daemon-reload",
			"systemctl --user enable tunn",
			"systemctl --user restart tunn",
		}
		if !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
	})

	t.Run("launchd_detached", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		if _, err := InstallLaunchd(home, nodeSpec(), Options{Run: run.run, KeepUnchanged: true}); err != nil {
			t.Fatal(err)
		}
		run.calls = nil

		var log strings.Builder
		var detached []string
		warned := 0
		opt := Options{
			Run:           run.run,
			Log:           &log,
			KeepUnchanged: true,
			ForceRestart:  true,
			Detach:        func(s string) error { detached = append(detached, s); return nil },
			RestartDelay:  2,
			Warn:          func() { warned++ },
		}
		if _, err := InstallLaunchd(home, nodeSpec(), opt); err != nil {
			t.Fatalf("InstallLaunchd(ForceRestart): %v", err)
		}
		if len(run.calls) != 0 {
			t.Errorf("expected no sync launchctl calls, got %v", run.calls)
		}
		if warned != 1 {
			t.Errorf("warned = %d, want 1", warned)
		}
		if len(detached) != 1 {
			t.Fatalf("detached = %v, want 1 script", detached)
		}
		for _, want := range []string{"sleep 2", "launchctl bootout", "launchctl bootstrap", "launchctl kickstart -k"} {
			if !strings.Contains(detached[0], want) {
				t.Errorf("launchd script missing %q:\n%s", want, detached[0])
			}
		}
		if strings.Contains(log.String(), "unit unchanged") {
			t.Errorf("unexpected unchanged log: %q", log.String())
		}
	})

	t.Run("launchd_sync", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		if _, err := InstallLaunchd(home, nodeSpec(), Options{Run: run.run, KeepUnchanged: true}); err != nil {
			t.Fatal(err)
		}
		run.calls = nil

		opt := Options{Run: run.run, KeepUnchanged: true, ForceRestart: true}
		if _, err := InstallLaunchd(home, nodeSpec(), opt); err != nil {
			t.Fatalf("InstallLaunchd(ForceRestart sync): %v", err)
		}
		joined := strings.Join(run.calls, "\n")
		if !strings.Contains(joined, "launchctl bootout") || !strings.Contains(joined, "launchctl bootstrap") {
			t.Errorf("expected bootout+bootstrap, got %v", run.calls)
		}
	})

	t.Run("schtasks_unchanged", func(t *testing.T) {
		origWait := schtasksStopWait
		schtasksStopWait = 0
		t.Cleanup(func() { schtasksStopWait = origWait })

		stateDir := t.TempDir()
		run := &fakeRun{}
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-100-200-300-1001", nodeSpec(), Options{Run: run.run, KeepUnchanged: true}); err != nil {
			t.Fatal(err)
		}
		run.calls = nil

		var log strings.Builder
		opt := Options{Run: run.run, Log: &log, KeepUnchanged: true, ForceRestart: true}
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-100-200-300-1001", nodeSpec(), opt); err != nil {
			t.Fatalf("InstallSchtasks(ForceRestart): %v", err)
		}
		xmlPath := TaskXMLPath(stateDir, "tunn")
		want := []string{
			"schtasks /End /TN tunn",
			"schtasks /Create /TN tunn /XML " + xmlPath + " /F",
			"schtasks /Run /TN tunn",
		}
		if !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if strings.Contains(log.String(), "unit unchanged") {
			t.Errorf("unexpected unchanged log: %q", log.String())
		}
	})
}

func TestInstallSchtasksReadyPolling(t *testing.T) {
	prevWait := schtasksStopWait
	schtasksStopWait = 0
	t.Cleanup(func() { schtasksStopWait = prevWait })

	t.Run("ready after retries keeps task", func(t *testing.T) {
		stateDir := t.TempDir()
		run := &fakeRun{}
		polls := 0
		path, err := InstallSchtasks(stateDir, "S-1-5-21-1", nodeSpec(), Options{
			Run:          run.run,
			ReadyTimeout: 200 * time.Millisecond,
			ReadyPoll:    5 * time.Millisecond,
			Ready: func() bool {
				polls++
				return polls >= 3
			},
		})
		if err != nil {
			t.Fatalf("InstallSchtasks: %v", err)
		}
		if polls != 3 {
			t.Errorf("polls = %d, want 3", polls)
		}
		if !FileExists(path) {
			t.Errorf("task XML %s removed unexpectedly", path)
		}
	})

	t.Run("ready timeout removes non-starting task and returns ErrTaskDidNotStart", func(t *testing.T) {
		stateDir := t.TempDir()
		run := &fakeRun{}
		xmlPath := TaskXMLPath(stateDir, "tunn")
		path, err := InstallSchtasks(stateDir, "S-1-5-21-1", nodeSpec(), Options{
			Run:          run.run,
			ReadyTimeout: 30 * time.Millisecond,
			ReadyPoll:    5 * time.Millisecond,
			Ready:        func() bool { return false },
		})
		if !errors.Is(err, ErrTaskDidNotStart) {
			t.Fatalf("err = %v, want ErrTaskDidNotStart", err)
		}
		if path != "" {
			t.Errorf("path = %q, want empty on cleanup", path)
		}
		if FileExists(xmlPath) {
			t.Errorf("non-starting task XML still exists at %s", xmlPath)
		}
		joined := strings.Join(run.calls, "\n")
		if !strings.Contains(joined, "schtasks /Delete /TN tunn /F") {
			t.Errorf("expected task deletion on timeout, calls:\n%s", joined)
		}
	})

	t.Run("first install removes task and XML when Run fails", func(t *testing.T) {
		stateDir := t.TempDir()
		xmlPath := TaskXMLPath(stateDir, "tunn")
		run := &fakeRun{fail: map[string]error{
			"schtasks /Run /TN tunn": os.ErrPermission,
		}}
		if _, err := InstallSchtasks(stateDir, "S-1-5-21-1", nodeSpec(), Options{Run: run.run}); err == nil {
			t.Fatal("expected error when schtasks /Run fails")
		}
		if FileExists(xmlPath) {
			t.Errorf("failed /Run left stale XML at %s", xmlPath)
		}
		joined := strings.Join(run.calls, "\n")
		if !strings.Contains(joined, "schtasks /Delete /TN tunn /F") {
			t.Errorf("expected task deletion on /Run failure, calls:\n%s", joined)
		}
	})
}

func TestUninstallNoStopHelpers(t *testing.T) {
	t.Parallel()

	t.Run("systemd_no_stop", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{}
		actions, err := UninstallSystemdNoStop(home, "tunn", run.run)
		if err != nil {
			t.Fatalf("UninstallSystemdNoStop: %v", err)
		}
		wantCalls := []string{
			"systemctl --user show-environment",
			"systemctl --user disable tunn",
			"systemctl --user show-environment",
			"systemctl --user daemon-reload",
		}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", run.calls, wantCalls)
		}
		for _, c := range run.calls {
			if strings.Contains(c, "--now") {
				t.Fatalf("UninstallSystemdNoStop must never pass --now: %v", run.calls)
			}
		}
		if FileExists(path) {
			t.Fatal("unit file still present")
		}
		if len(actions) == 0 {
			t.Fatal("expected non-empty actions")
		}
		// Idempotent when absent.
		run.calls = nil
		if acts, err := UninstallSystemdNoStop(home, "tunn", run.run); err != nil || acts != nil || len(run.calls) != 0 {
			t.Fatalf("second call = (%v, %v, calls=%v), want (nil, nil, [])", acts, err, run.calls)
		}
	})

	t.Run("launchd_no_stop", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		path := PlistPath(home, "sh.tunn.client")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{}
		actions, err := UninstallLaunchdNoStop(home, "sh.tunn.client", run.run)
		if err != nil {
			t.Fatalf("UninstallLaunchdNoStop: %v", err)
		}
		if len(run.calls) != 0 {
			t.Fatalf("UninstallLaunchdNoStop must not invoke launchctl bootout, got %v", run.calls)
		}
		if FileExists(path) {
			t.Fatal("plist still present")
		}
		if want := []string{"removed " + path}; !reflect.DeepEqual(actions, want) {
			t.Fatalf("actions = %v, want %v", actions, want)
		}
		if acts, err := UninstallLaunchdNoStop(home, "sh.tunn.client", run.run); err != nil || acts != nil {
			t.Fatalf("second call = (%v, %v), want (nil, nil)", acts, err)
		}
	})

	t.Run("schtasks_no_stop", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		path := TaskXMLPath(stateDir, "tunn-node")
		if err := os.WriteFile(path, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		run := &fakeRun{}
		actions, err := UninstallSchtasksNoStop(stateDir, "tunn-node", run.run)
		if err != nil {
			t.Fatalf("UninstallSchtasksNoStop: %v", err)
		}
		wantCalls := []string{
			"schtasks /?",
			"schtasks /Query /TN tunn-node",
			"schtasks /Delete /TN tunn-node /F",
		}
		if !reflect.DeepEqual(run.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", run.calls, wantCalls)
		}
		for _, c := range run.calls {
			if strings.Contains(c, "/End") {
				t.Fatalf("UninstallSchtasksNoStop must never invoke /End: %v", run.calls)
			}
		}
		if FileExists(path) {
			t.Fatal("XML file still present")
		}
		if want := []string{"deleted scheduled task tunn-node", "removed " + path}; !reflect.DeepEqual(actions, want) {
			t.Fatalf("actions = %v, want %v", actions, want)
		}
		run.calls = nil
		if acts, err := UninstallSchtasksNoStop(stateDir, "tunn-node", run.run); err != nil || acts != nil || len(run.calls) != 0 {
			t.Fatalf("second call = (%v, %v, calls=%v), want (nil, nil, [])", acts, err, run.calls)
		}
	})
}

func TestRefreshSystemdDirectPort(t *testing.T) {
	baseSpec := func(withPort bool) Spec {
		env := map[string]string{
			"PATH":       "/usr/bin:/bin",
			"TUNN_CACHE": "/cache/tunn.sh",
			"TUNN_SSH":   "ssh",
		}
		if withPort {
			env["TUNN_DIRECT_PORT"] = "61641"
		}
		return Spec{
			Description:  "tunn (tunn.sh node)",
			UnitName:     "tunn",
			LaunchLabel:  "sh.tunn.client",
			Argv:         []string{"/cache/tunn", "_daemon"},
			Env:          env,
			LogPath:      "/state/daemon.log",
			KeepChildren: true,
		}
	}

	t.Run("preserves_when_prev_installed_with_direct_port_flag", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		// Simulates `tunn connect --direct-port 61641` initial install, then refresh
		// with updated unit argv (e.g. legacy flags removed).
		prevSpec := baseSpec(true)
		prevSpec.Argv = []string{"/cache/tunn", "_daemon", "--relay", "tunn.sh"}
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(RenderSystemd(prevSpec)), 0o644); err != nil {
			t.Fatal(err)
		}

		spec := baseSpec(true)
		var refreshed string
		if _, err := InstallSystemd(home, spec, Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(p string) { refreshed = p },
		}); err != nil {
			t.Fatalf("InstallSystemd(RefreshOnly): %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want := RenderSystemd(spec); string(got) != want {
			t.Errorf("unit =\n%s\nwant\n%s", got, want)
		}
		if !strings.Contains(string(got), `Environment="TUNN_DIRECT_PORT=61641"`) {
			t.Errorf("refreshed unit lost TUNN_DIRECT_PORT:\n%s", got)
		}
		if refreshed != path {
			t.Errorf("refreshed = %q, want %q", refreshed, path)
		}
		if want := []string{"systemctl --user daemon-reload"}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
	})

	t.Run("preserves_when_prev_installed_with_env_unchanged", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		// Simulates `TUNN_DIRECT_PORT=61641 tunn connect` initial install, then
		// self-upgrade refresh with no drift: unit stays byte-identical with zero verbs.
		spec := baseSpec(true)
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		initial := RenderSystemd(spec)
		if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		refreshed := false
		if _, err := InstallSystemd(home, spec, Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(string) { refreshed = true },
		}); err != nil {
			t.Fatalf("InstallSystemd(RefreshOnly): %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != initial {
			t.Errorf("unit changed:\ngot:\n%s\nwant:\n%s", got, initial)
		}
		if refreshed || len(run.calls) != 0 {
			t.Errorf("unchanged unit triggered refresh=%v calls=%v", refreshed, run.calls)
		}
	})

	t.Run("migrates_manual_execstart_direct_port_to_env", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		// Simulates a unit manually edited to pass --direct-port in ExecStart
		// without an Environment="TUNN_DIRECT_PORT=..." line.
		prevSpec := baseSpec(false)
		prevSpec.Argv = []string{"/cache/tunn", "_daemon", "--direct-port", "61641"}
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(RenderSystemd(prevSpec)), 0o644); err != nil {
			t.Fatal(err)
		}

		spec := baseSpec(true)
		var refreshed string
		if _, err := InstallSystemd(home, spec, Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(p string) { refreshed = p },
		}); err != nil {
			t.Fatalf("InstallSystemd(RefreshOnly): %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want := RenderSystemd(spec); string(got) != want {
			t.Errorf("unit =\n%s\nwant\n%s", got, want)
		}
		if !strings.Contains(string(got), `Environment="TUNN_DIRECT_PORT=61641"`) {
			t.Errorf("migrated unit missing TUNN_DIRECT_PORT:\n%s", got)
		}
		if strings.Contains(string(got), "--direct-port") {
			t.Errorf("migrated unit still contains --direct-port:\n%s", got)
		}
		if refreshed != path {
			t.Errorf("refreshed = %q, want %q", refreshed, path)
		}
		if want := []string{"systemctl --user daemon-reload"}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
	})

	t.Run("omits_external_direct_port_and_skips_rewrite_when_unchanged", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		// Simulates a host where TUNN_DIRECT_PORT is injected externally via
		// /etc/environment.d/ or a systemd drop-in: on-disk unit has neither
		// TUNN_DIRECT_PORT= nor --direct-port.
		initial := RenderSystemd(baseSpec(false))
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		spec := baseSpec(true)
		refreshed := false
		if _, err := InstallSystemd(home, spec, Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(string) { refreshed = true },
		}); err != nil {
			t.Fatalf("InstallSystemd(RefreshOnly): %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != initial {
			t.Errorf("unit was unexpectedly modified:\ngot:\n%s\nwant:\n%s", got, initial)
		}
		if strings.Contains(string(got), "TUNN_DIRECT_PORT") {
			t.Errorf("external TUNN_DIRECT_PORT must not be baked into unit:\n%s", got)
		}
		if refreshed || len(run.calls) != 0 {
			t.Errorf("unchanged unit triggered refresh=%v calls=%v", refreshed, run.calls)
		}
		// Caller's spec.Env map must not be mutated.
		if gotPort := spec.Env["TUNN_DIRECT_PORT"]; gotPort != "61641" {
			t.Errorf("caller spec.Env[TUNN_DIRECT_PORT] mutated to %q, want 61641", gotPort)
		}
	})

	t.Run("omits_external_direct_port_when_rewriting_stale_unit", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		run := &fakeRun{}
		// External TUNN_DIRECT_PORT with a stale unit (legacy --relay flag):
		// refresh rewrites the unit to clean argv without injecting TUNN_DIRECT_PORT.
		prevSpec := baseSpec(false)
		prevSpec.Argv = []string{"/cache/tunn", "_daemon", "--relay", "tunn.sh"}
		path := UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(RenderSystemd(prevSpec)), 0o644); err != nil {
			t.Fatal(err)
		}

		spec := baseSpec(true)
		var refreshed string
		if _, err := InstallSystemd(home, spec, Options{
			Run:         run.run,
			RefreshOnly: true,
			Refreshed:   func(p string) { refreshed = p },
		}); err != nil {
			t.Fatalf("InstallSystemd(RefreshOnly): %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want := RenderSystemd(baseSpec(false)); string(got) != want {
			t.Errorf("unit =\n%s\nwant\n%s", got, want)
		}
		if strings.Contains(string(got), "TUNN_DIRECT_PORT") {
			t.Errorf("external TUNN_DIRECT_PORT must not be baked into rewritten unit:\n%s", got)
		}
		if refreshed != path {
			t.Errorf("refreshed = %q, want %q", refreshed, path)
		}
		if want := []string{"systemctl --user daemon-reload"}; !reflect.DeepEqual(run.calls, want) {
			t.Errorf("calls = %v, want %v", run.calls, want)
		}
		if gotPort := spec.Env["TUNN_DIRECT_PORT"]; gotPort != "61641" {
			t.Errorf("caller spec.Env[TUNN_DIRECT_PORT] mutated to %q, want 61641", gotPort)
		}
	})
}
