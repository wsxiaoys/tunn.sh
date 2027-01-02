package prefs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadMissingReturnsDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("got %+v, want %+v", got, Default())
	}
	if got, err := Load(""); err != nil || !reflect.DeepEqual(got, Default()) {
		t.Fatalf("Load empty dir: got %+v, err=%v", got, err)
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested", "data")
	want := Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	fi, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 0600", fi.Mode().Perm())
	}
}

func TestLoadPartialJSONDefaultsOmittedToTrue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"skill": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load partial: %v", err)
	}
	want := Default()
	want.Skill = false
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLoadInvalidJSONReturnsError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{bad json`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err == nil {
		t.Fatal("Load invalid JSON: expected error, got nil")
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("Load invalid JSON returned %+v, want Default()", got)
	}
}

func TestSaveEmptyDirErrors(t *testing.T) {
	t.Parallel()
	if err := Save("", Default()); err == nil {
		t.Fatal("Save empty dir: expected error, got nil")
	}
}

func TestSSH443DefaultAndRoundTrip(t *testing.T) {
	t.Parallel()
	if Default().SSH443 {
		t.Fatal("Default().SSH443 = true, want false")
	}

	// Existing prefs.json without ssh_443 loads as false.
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if got.SSH443 {
		t.Fatalf("Load legacy JSON: SSH443 = true, want false")
	}

	// Save/Load round-trips SSH443: true.
	want := Prefs{SSHConfig: true, Skill: false, AutoUpdate: true, SSH443: true}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestWebPrefsRewriteForAndNormalize(t *testing.T) {
	t.Parallel()

	w := WebPrefs{
		Enabled: true,
		Rewrite: NormalizeRewrite(map[string]bool{
			" * ":                  true,
			"Laptop.TUNN:5173":     false,
			"http://dev.tunn":      true,
			"https://bad.tunn:443": true,
			"example.com:80":       true,
			"a.b.tunn:80":          true,
		}),
	}
	wantMap := map[string]bool{
		"*":                true,
		"laptop.tunn:5173": false,
		"dev.tunn:80":      true,
	}
	if !reflect.DeepEqual(w.Rewrite, wantMap) {
		t.Fatalf("NormalizeRewrite = %v, want %v", w.Rewrite, wantMap)
	}

	cases := []struct {
		origin       string
		wantEnabled  bool
		wantExplicit bool
	}{
		{"laptop.tunn:5173", false, true},
		{"LAPTOP.TUNN:5173", false, true},
		{"dev.tunn", true, true},
		{"dev.tunn:80", true, true},
		{"other.tunn:3000", true, false}, // wildcard
		{"example.com:80", false, false}, // invalid origin
		{"", false, false},
	}
	for _, tc := range cases {
		en, exp := w.RewriteFor(tc.origin)
		if en != tc.wantEnabled || exp != tc.wantExplicit {
			t.Errorf("RewriteFor(%q) = (%v, %v), want (%v, %v)", tc.origin, en, exp, tc.wantEnabled, tc.wantExplicit)
		}
	}

	// Empty WebPrefs defaults to (false, false).
	if en, exp := (WebPrefs{}).RewriteFor("laptop.tunn:5173"); en || exp {
		t.Errorf("empty WebPrefs.RewriteFor = (%v, %v), want (false, false)", en, exp)
	}
}

func TestWebPrefsSaveLoadRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := Prefs{
		SSHConfig:  true,
		Skill:      false,
		AutoUpdate: true,
		SSH443:     true,
		Web: WebPrefs{
			Enabled: true,
			Rewrite: map[string]bool{
				"*":                true,
				"laptop.tunn:5173": false,
			},
		},
	}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestNodeDeviceRelayDefaultsAndRoundTrip(t *testing.T) {
	t.Parallel()

	def := Default()
	if !def.Node.PeerRelay || !def.Node.MDNS {
		t.Fatalf("Default().Node = %+v, want PeerRelay=true MDNS=true", def.Node)
	}
	if def.Node.Enabled || def.Node.Shell != "" {
		t.Fatalf("Default().Node = %+v, want zero Enabled/Shell", def.Node)
	}
	if def.Device != (DevicePrefs{}) {
		t.Fatalf("Default().Device = %+v, want zero", def.Device)
	}
	if def.Relay != "" || def.PanelPort != 0 {
		t.Fatalf("Default().Relay=%q PanelPort=%d, want zero", def.Relay, def.PanelPort)
	}

	// EffectiveRelay helper.
	for _, tc := range []struct {
		relay string
		want  string
	}{
		{"", DefaultRelay},
		{"   ", DefaultRelay},
		{"relay.example.com:2222", "relay.example.com:2222"},
		{"  relay.example.com  ", "relay.example.com"},
	} {
		p := Prefs{Relay: tc.relay}
		if got := p.EffectiveRelay(); got != tc.want {
			t.Errorf("Prefs{Relay:%q}.EffectiveRelay() = %q, want %q", tc.relay, got, tc.want)
		}
	}

	// EffectivePanelPort helper.
	for _, tc := range []struct {
		port int
		want int
	}{
		{0, DefaultPanelPort},
		{-1, DefaultPanelPort},
		{65535, DefaultPanelPort},
		{70000, DefaultPanelPort},
		{1, 1},
		{22879, 22879},
		{23879, 23879},
		{65534, 65534},
	} {
		p := Prefs{PanelPort: tc.port}
		if got := p.EffectivePanelPort(); got != tc.want {
			t.Errorf("Prefs{PanelPort:%d}.EffectivePanelPort() = %d, want %d", tc.port, got, tc.want)
		}
	}

	// Minimal legacy prefs.json (no relay/node/device) loads with Node defaults.
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load minimal legacy: %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("Load minimal legacy = %+v, want Default()", got)
	}

	// Partial node object defaults omitted peer_relay and mdns to true.
	if err := os.WriteFile(Path(dir), []byte(`{"node":{"enabled":true,"shell":"tmux"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load partial node: %v", err)
	}
	if !got.Node.Enabled || got.Node.Shell != "tmux" || !got.Node.PeerRelay || !got.Node.MDNS {
		t.Fatalf("Load partial node = %+v, want Enabled=true Shell=tmux PeerRelay=true MDNS=true", got.Node)
	}

	// Explicit false for peer_relay / mdns is preserved on Load and across Save/Load.
	if err := os.WriteFile(Path(dir), []byte(`{"node":{"peer_relay":false}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load explicit false peer_relay: %v", err)
	}
	if got.Node.PeerRelay || !got.Node.MDNS {
		t.Fatalf("Load explicit false peer_relay = %+v, want PeerRelay=false MDNS=true", got.Node)
	}

	allFalseNode := Default()
	allFalseNode.Node = NodePrefs{Enabled: false, PeerRelay: false, MDNS: false}
	if err := Save(dir, allFalseNode); err != nil {
		t.Fatalf("Save all-false node: %v", err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load all-false node: %v", err)
	}
	if !reflect.DeepEqual(got, allFalseNode) {
		t.Fatalf("round-trip all-false node: got %+v, want %+v", got, allFalseNode)
	}

	// Full round-trip of Relay, Node, and Device.
	full := Prefs{
		Relay:      "relay.example.com:2222",
		PanelPort:  23879,
		SSHConfig:  true,
		Skill:      false,
		AutoUpdate: true,
		SSH443:     true,
		Web: WebPrefs{
			Enabled: true,
			Rewrite: map[string]bool{"*": true},
		},
		Node: NodePrefs{
			Enabled:   true,
			Shell:     "tmux new -As main",
			PeerRelay: false,
			MDNS:      true,
		},
		Device: DevicePrefs{
			Enabled: true,
		},
	}
	if err := Save(dir, full); err != nil {
		t.Fatalf("Save full: %v", err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load full: %v", err)
	}
	if !reflect.DeepEqual(got, full) {
		t.Fatalf("round-trip full: got %+v, want %+v", got, full)
	}
}

func TestUpdateBasicsAndAbortOnError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	if _, err := Update("", func(*Prefs) error { return nil }); err == nil {
		t.Fatal("Update with empty dataDir succeeded, want error")
	}
	if _, err := Update(dir, nil); err == nil {
		t.Fatal("Update with nil fn succeeded, want error")
	}

	// Seed via Update and verify normalization and return value.
	got, err := Update(dir, func(p *Prefs) error {
		p.Relay = "relay.example.test:2222"
		p.Node.Enabled = true
		p.Web.Rewrite = map[string]bool{
			"VITE.TUNN:5173": true,
			"not-valid":      true,
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Update seed: %v", err)
	}
	if !got.Node.Enabled || got.Relay != "relay.example.test:2222" {
		t.Fatalf("Update returned %+v", got)
	}
	if want := map[string]bool{"vite.tunn:5173": true}; !reflect.DeepEqual(got.Web.Rewrite, want) {
		t.Fatalf("Update returned Rewrite=%+v, want %+v", got.Web.Rewrite, want)
	}

	// Returning a sentinel error aborts without modifying disk.
	errAbort := errors.New("abort")
	_, err = Update(dir, func(p *Prefs) error {
		p.Device.Enabled = true
		return errAbort
	})
	if !errors.Is(err, errAbort) {
		t.Fatalf("Update abort err = %v, want %v", err, errAbort)
	}
	after, err := Load(dir)
	if err != nil {
		t.Fatalf("Load after abort: %v", err)
	}
	if after.Device.Enabled {
		t.Fatal("aborted Update wrote Device.Enabled=true to disk")
	}
}

func TestUpdateConcurrentGoroutinesDisjointFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const nOrigins = 12

	var wg sync.WaitGroup
	errCh := make(chan error, nOrigins+4)
	start := make(chan struct{})
	run := func(fn func(*Prefs) error) {
		defer wg.Done()
		<-start
		if _, err := Update(dir, fn); err != nil {
			errCh <- err
		}
	}

	wg.Add(nOrigins + 4)
	go run(func(p *Prefs) error {
		runtime.Gosched()
		p.Node.Enabled = true
		p.Node.Shell = "rex"
		return nil
	})
	go run(func(p *Prefs) error {
		runtime.Gosched()
		p.Device.Enabled = true
		p.PanelPort = 23879
		return nil
	})
	go run(func(p *Prefs) error {
		runtime.Gosched()
		p.Web.Enabled = true
		return nil
	})
	go run(func(p *Prefs) error {
		runtime.Gosched()
		p.Relay = "relay.example.test:2222"
		p.SSH443 = true
		return nil
	})
	for i := range nOrigins {
		origin := fmt.Sprintf("node-%d.tunn:%d", i, 3000+i)
		go run(func(p *Prefs) error {
			if p.Web.Rewrite == nil {
				p.Web.Rewrite = make(map[string]bool)
			}
			p.Web.Rewrite[origin] = true
			return nil
		})
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Update failed: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !got.Node.Enabled || got.Node.Shell != "rex" ||
		!got.Device.Enabled || got.PanelPort != 23879 ||
		!got.Web.Enabled || got.Relay != "relay.example.test:2222" || !got.SSH443 {
		t.Fatalf("disjoint fields clobbered: %+v", got)
	}
	if len(got.Web.Rewrite) != nOrigins {
		t.Fatalf("Web.Rewrite has %d entries, want %d: %+v", len(got.Web.Rewrite), nOrigins, got.Web.Rewrite)
	}
	for i := range nOrigins {
		origin := fmt.Sprintf("node-%d.tunn:%d", i, 3000+i)
		if !got.Web.Rewrite[origin] {
			t.Errorf("Web.Rewrite missing %q", origin)
		}
	}
}

func TestUpdateCrossProcessHelper(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("TUNN_TEST_PREFS_UPDATE_DIR")
	field := os.Getenv("TUNN_TEST_PREFS_UPDATE_FIELD")
	if dir == "" || field == "" {
		return
	}
	_, err := Update(dir, func(p *Prefs) error {
		runtime.Gosched()
		switch field {
		case "node":
			p.Node.Enabled = true
			p.Node.Shell = "tmux"
		case "device":
			p.Device.Enabled = true
			p.PanelPort = 23456
		case "web":
			p.Web.Enabled = true
			if p.Web.Rewrite == nil {
				p.Web.Rewrite = make(map[string]bool)
			}
			p.Web.Rewrite["app.tunn:5173"] = true
		case "relay":
			p.Relay = "relay.example.test:2222"
			p.SSH443 = true
		default:
			return fmt.Errorf("unknown field %q", field)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("helper Update(%s): %v", field, err)
	}
}

func TestUpdateCrossProcessDisjointFields(t *testing.T) {
	t.Parallel()
	if os.Getenv("TUNN_TEST_PREFS_UPDATE_DIR") != "" {
		return
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	fields := []string{"node", "device", "web", "relay"}
	cmds := make([]*exec.Cmd, len(fields))
	for i, f := range fields {
		cmd := exec.Command(exe, "-test.run=^TestUpdateCrossProcessHelper$")
		cmd.Env = append(os.Environ(),
			"TUNN_TEST_PREFS_UPDATE_DIR="+dir,
			"TUNN_TEST_PREFS_UPDATE_FIELD="+f,
		)
		cmds[i] = cmd
	}
	for _, cmd := range cmds {
		if err := cmd.Start(); err != nil {
			t.Fatalf("start helper: %v", err)
		}
	}
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("helper %s failed: %v", fields[i], err)
		}
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !got.Node.Enabled || got.Node.Shell != "tmux" ||
		!got.Device.Enabled || got.PanelPort != 23456 ||
		!got.Web.Enabled || !got.Web.Rewrite["app.tunn:5173"] ||
		got.Relay != "relay.example.test:2222" || !got.SSH443 {
		t.Fatalf("cross-process Update clobbered disjoint fields: %+v", got)
	}
}

func TestNormalizeExposeTarget(t *testing.T) {
	t.Parallel()
	good := []struct {
		in   string
		want string
	}{
		{"3000", "127.0.0.1:3000"},
		{":3000", "127.0.0.1:3000"},
		{" 8080 ", "127.0.0.1:8080"},
		{"127.0.0.1:3000", "127.0.0.1:3000"},
		{"localhost:5173", "localhost:5173"},
		{"[::1]:3000", "[::1]:3000"},
		{"1", "127.0.0.1:1"},
		{"65535", "127.0.0.1:65535"},
	}
	for _, tc := range good {
		got, err := NormalizeExposeTarget(tc.in)
		if err != nil {
			t.Errorf("NormalizeExposeTarget(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeExposeTarget(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	bad := []string{
		"",
		"   ",
		"0",
		"65536",
		"-1",
		"+3000",
		"abc",
		"127.0.0.1:0",
		"127.0.0.1:70000",
		"127.0.0.1:http",
		"127.0.0.1:",
		"bad host:3000",
		"127.0.0.1:3000\n",
	}
	for _, in := range bad {
		if got, err := NormalizeExposeTarget(in); err == nil {
			t.Errorf("NormalizeExposeTarget(%q) = %q, want error", in, got)
		}
	}
}

func TestNormalizeExposeRulesValidationAndDuplicates(t *testing.T) {
	t.Parallel()

	maxName := strings.Repeat("a", MaxExposeNameLen) // 54 chars
	rules, err := NormalizeExposeRules([]ExposeRule{
		{Name: " Web-UI ", Target: ":8080", PreserveHost: true, Auth: "alice:s3cr3t"},
		{Name: "API", Target: "localhost:9000"},
		{Name: maxName, Target: "3000"},
	})
	if err != nil {
		t.Fatalf("NormalizeExposeRules valid: %v", err)
	}
	want := []ExposeRule{
		{Name: "web-ui", Target: "127.0.0.1:8080", PreserveHost: true, Auth: "alice:s3cr3t"},
		{Name: "api", Target: "localhost:9000"},
		{Name: maxName, Target: "127.0.0.1:3000"},
	}
	if !reflect.DeepEqual(rules, want) {
		t.Fatalf("got %+v, want %+v", rules, want)
	}

	// Duplicate names (case-insensitive) rejected.
	if _, err := NormalizeExposeRules([]ExposeRule{
		{Name: "web", Target: "3000"},
		{Name: "WEB", Target: "4000"},
	}); err == nil {
		t.Fatal("expected error for duplicate case-insensitive name")
	}

	// Empty, whitespace-only, >54-char, and invalid names rejected.
	for _, badName := range []string{
		"",
		"   ",
		strings.Repeat("a", MaxExposeNameLen+1),
		"-bad",
		"bad-",
		"bad.name",
		"bad_name",
		"a b",
	} {
		if _, err := NormalizeExposeName(badName); err == nil {
			t.Errorf("NormalizeExposeName(%q): expected error", badName)
		}
		if _, err := NormalizeExposeRule(ExposeRule{Name: badName, Target: "3000"}); err == nil {
			t.Errorf("NormalizeExposeRule(name=%q): expected error", badName)
		}
	}

	// Invalid auth formats rejected.
	for _, badAuth := range []string{"nocolon", ":pass", "user:", ":", "u:p\n"} {
		if _, err := NormalizeExposeRule(ExposeRule{Name: "web", Target: "3000", Auth: badAuth}); err == nil {
			t.Errorf("NormalizeExposeRule(auth=%q): expected error", badAuth)
		}
	}
}

func TestLoadDropsLegacyEmptyExposeRulesSafely(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Legacy prefs.json containing an unnamed rule and an overlong rule alongside
	// a valid named rule and unrelated settings.
	legacyJSON := `{
  "relay": "relay.example.test:2222",
  "ssh_config": false,
  "node": {"enabled": true, "peer_relay": true, "mdns": false},
  "expose": [
    {"target": "127.0.0.1:3000"},
    {"name": "", "target": "127.0.0.1:3001"},
    {"name": "` + strings.Repeat("x", MaxExposeNameLen+1) + `", "target": "127.0.0.1:3002"},
    {"name": "API", "target": ":8080", "preserve_host": true}
  ]
}`
	if err := os.WriteFile(Path(dir), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy prefs: %v", err)
	}
	if got.Relay != "relay.example.test:2222" || got.SSHConfig || !got.Node.Enabled || got.Node.MDNS {
		t.Fatalf("unrelated settings broken by legacy expose cleanup: %+v", got)
	}
	wantExpose := []ExposeRule{
		{Name: "api", Target: "127.0.0.1:8080", PreserveHost: true},
	}
	if !reflect.DeepEqual(got.Expose, wantExpose) {
		t.Fatalf("loaded Expose = %+v, want %+v", got.Expose, wantExpose)
	}
}

func TestExposeRoundTripCloneUpsertRemoveAndMode0600(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Pre-create a world-readable prefs.json to verify Save/Update tightens it to 0600.
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	updated, err := Update(dir, func(p *Prefs) error {
		var uerr error
		p.Expose, _, uerr = UpsertExposeRule(p.Expose, ExposeRule{
			Name:         "web",
			Target:       "3000",
			PreserveHost: true,
			Auth:         "dev:secret-pass",
		})
		if uerr != nil {
			return uerr
		}
		p.Expose, _, uerr = UpsertExposeRule(p.Expose, ExposeRule{
			Name:   "API",
			Target: ":8080",
		})
		return uerr
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(Path(dir))
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("prefs.json mode = %o, want 0600", fi.Mode().Perm())
		}
	}

	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(loaded, updated) {
		t.Fatalf("loaded = %+v, want %+v", loaded, updated)
	}
	if len(loaded.Expose) != 2 || loaded.Expose[0].Name != "web" || loaded.Expose[0].Target != "127.0.0.1:3000" || loaded.Expose[1].Name != "api" {
		t.Fatalf("unexpected Expose rules: %+v", loaded.Expose)
	}

	// Clone must deep-copy Expose slice.
	cloned := loaded.Clone()
	cloned.Expose[0].Target = "127.0.0.1:9999"
	if loaded.Expose[0].Target != "127.0.0.1:3000" {
		t.Fatalf("Clone aliased Expose slice: loaded[0].Target = %q", loaded.Expose[0].Target)
	}

	// Upsert replaces existing rule by normalized name.
	next, norm, err := UpsertExposeRule(loaded.Expose, ExposeRule{Name: "API", Target: "9090"})
	if err != nil {
		t.Fatalf("UpsertExposeRule replace: %v", err)
	}
	if norm.Name != "api" || norm.Target != "127.0.0.1:9090" || len(next) != 2 || next[1].Target != "127.0.0.1:9090" {
		t.Fatalf("UpsertExposeRule replace got %+v", next)
	}

	// Remove with empty name is a no-op; remove by name works.
	if afterEmpty, removedEmpty := RemoveExposeRule(next, ""); removedEmpty || len(afterEmpty) != 2 {
		t.Fatalf("RemoveExposeRule(empty) = (%+v, %v), want untouched", afterEmpty, removedEmpty)
	}
	afterRm, removed := RemoveExposeRule(next, "API")
	if !removed || len(afterRm) != 1 || afterRm[0].Name != "web" {
		t.Fatalf("RemoveExposeRule(API) = (%+v, %v)", afterRm, removed)
	}
	afterRm2, removed2 := RemoveExposeRule(afterRm, "web")
	if !removed2 || afterRm2 != nil {
		t.Fatalf("RemoveExposeRule(web) = (%+v, %v)", afterRm2, removed2)
	}

	// Save rejects invalid/unnamed Expose rules without clobbering existing prefs.json.
	badPrefs := loaded.Clone()
	badPrefs.Expose = append(badPrefs.Expose, ExposeRule{Name: "", Target: "3000"})
	if err := Save(dir, badPrefs); err == nil {
		t.Fatal("Save unnamed Expose: expected error, got nil")
	}
	badPrefs2 := loaded.Clone()
	badPrefs2.Expose = append(badPrefs2.Expose, ExposeRule{Name: "bad.name", Target: "3000"})
	if err := Save(dir, badPrefs2); err == nil {
		t.Fatal("Save invalid Expose: expected error, got nil")
	}
	stillGood, err := Load(dir)
	if err != nil || !reflect.DeepEqual(stillGood, loaded) {
		t.Fatalf("Save invalid Expose clobbered prefs.json: got %+v, err=%v", stillGood, err)
	}
}

func TestNodePrefsLegacyFieldsIgnoredAndDropped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Default prefs never serialize removed legacy fields.
	if err := Save(dir, Default()); err != nil {
		t.Fatalf("Save default: %v", err)
	}
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "use_host_key") || strings.Contains(string(raw), "no_ssh_identity") || strings.Contains(string(raw), "has_local_device") || strings.Contains(string(raw), "direct_port") {
		t.Fatalf("default prefs.json should omit retired fields:\n%s", string(raw))
	}

	// Legacy prefs.json containing retired use_host_key / cached role / direct_port
	// fields loads cleanly and drops those fields on the next Save.
	legacyJSON := `{
  "ssh_config": true,
  "node": {
    "enabled": true,
    "peer_relay": true,
    "mdns": true,
    "direct_port": 41641,
    "use_host_key": true,
    "no_ssh_identity": true,
    "has_local_device": true
  }
}
`
	if err := os.WriteFile(Path(dir), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy prefs.json: %v", err)
	}
	if !loaded.SSHConfig || !loaded.Node.Enabled {
		t.Fatalf("Load legacy prefs = %+v, want SSHConfig=true Node.Enabled=true", loaded)
	}

	if err := Save(dir, loaded); err != nil {
		t.Fatalf("Save after loading legacy prefs: %v", err)
	}
	raw, err = os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "use_host_key") || strings.Contains(string(raw), "no_ssh_identity") || strings.Contains(string(raw), "has_local_device") || strings.Contains(string(raw), "direct_port") {
		t.Fatalf("Save should drop retired legacy fields:\n%s", string(raw))
	}
}

func TestLoadAndUpdateUTF8BOM(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"ssh_config":false,"skill":false,"auto_update":false,"relay":"custom.example:2222"}`)...)
	if err := os.WriteFile(Path(dir), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load UTF-8 BOM prefs.json: %v", err)
	}
	if got.SSHConfig || got.Skill || got.AutoUpdate || got.Relay != "custom.example:2222" {
		t.Fatalf("BOM prefs reset fields: got %+v", got)
	}

	// Update preserves all opt-outs and writes clean BOM-free JSON.
	updated, err := Update(dir, func(p *Prefs) error {
		p.SSH443 = true
		return nil
	})
	if err != nil {
		t.Fatalf("Update over UTF-8 BOM prefs.json: %v", err)
	}
	if updated.SSHConfig || updated.Skill || updated.AutoUpdate || !updated.SSH443 || updated.Relay != "custom.example:2222" {
		t.Fatalf("Update over BOM prefs lost fields: %+v", updated)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "prefs.json.corrupt.*"))
	if len(matches) != 0 {
		t.Fatalf("BOM prefs unexpectedly quarantined: %v", matches)
	}
}

func TestUpdateQuarantinesCorruptJSONAndRecovers(t *testing.T) {
	// Not parallel: swaps warnWriter and nowFunc seams.
	dir := t.TempDir()
	badContent := `{"ssh_config": false, "truncated`
	if err := os.WriteFile(Path(dir), []byte(badContent), 0o600); err != nil {
		t.Fatal(err)
	}

	var warnBuf strings.Builder
	origWarn, origNow := warnWriter, nowFunc
	warnWriter = &warnBuf
	nowFunc = func() time.Time { return time.Unix(1700000123, 0) }
	t.Cleanup(func() {
		warnWriter = origWarn
		nowFunc = origNow
	})

	updated, err := Update(dir, func(p *Prefs) error {
		p.Relay = "recovered.example:2222"
		return nil
	})
	if err != nil {
		t.Fatalf("Update over corrupt JSON: %v", err)
	}
	if updated.Relay != "recovered.example:2222" || !updated.SSHConfig || !updated.Skill || !updated.AutoUpdate {
		t.Fatalf("unexpected recovered prefs: %+v", updated)
	}

	qPath := filepath.Join(dir, "prefs.json.corrupt.1700000123")
	qBytes, err := os.ReadFile(qPath)
	if err != nil {
		t.Fatalf("expected quarantine file %s: %v", qPath, err)
	}
	if string(qBytes) != badContent {
		t.Fatalf("quarantine content = %q, want %q", qBytes, badContent)
	}

	warn := warnBuf.String()
	for _, wantSub := range []string{"WARNING", "prefs.json.corrupt.1700000123", "ssh_config/skill/auto_update"} {
		if !strings.Contains(warn, wantSub) {
			t.Errorf("warning = %q, want substring %q", warn, wantSub)
		}
	}

	// Subsequent reads and updates succeed cleanly.
	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load after recovery: %v", err)
	}
	if loaded.Relay != "recovered.example:2222" {
		t.Fatalf("loaded Relay = %q, want recovered.example:2222", loaded.Relay)
	}
}

func TestUpdateDoesNotQuarantineOnReadIOError(t *testing.T) {
	// Not parallel: swaps warnWriter seam.
	dir := t.TempDir()
	// Place a directory at prefs.json so ReadFile returns a non-JSON I/O error.
	if err := os.Mkdir(Path(dir), 0o700); err != nil {
		t.Fatal(err)
	}

	var warnBuf strings.Builder
	origWarn := warnWriter
	warnWriter = &warnBuf
	t.Cleanup(func() { warnWriter = origWarn })

	called := false
	_, err := Update(dir, func(p *Prefs) error {
		called = true
		return nil
	})
	if err == nil {
		t.Fatal("Update succeeded on unreadable prefs.json directory, want error")
	}
	if called {
		t.Fatal("Update invoked fn despite read I/O error")
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("unexpected quarantine warning on read I/O error: %q", warnBuf.String())
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "prefs.json.corrupt.*"))
	if len(matches) != 0 {
		t.Fatalf("read I/O error triggered quarantine: %v", matches)
	}
}

func TestGitHubStarredDefaultAndRoundTrip(t *testing.T) {
	t.Parallel()
	if Default().GitHubStarred {
		t.Fatal("Default().GitHubStarred = true, want false")
	}

	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if got.GitHubStarred {
		t.Fatalf("Load legacy JSON: GitHubStarred = true, want false")
	}

	// Default false is omitted from serialized JSON.
	if err := Save(dir, Default()); err != nil {
		t.Fatalf("Save default: %v", err)
	}
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "github_starred") {
		t.Fatalf("default prefs JSON should omit github_starred:\n%s", raw)
	}

	// True round-trips cleanly.
	want := Default()
	want.GitHubStarred = true
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save starred: %v", err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load starred: %v", err)
	}
	if !got.GitHubStarred {
		t.Fatalf("Load starred: GitHubStarred = false, want true")
	}
}

func TestLegacyDaemonManagedIgnoredAndHasActiveSubsystems(t *testing.T) {
	t.Parallel()
	if Default().HasActiveSubsystems() {
		t.Fatal("Default().HasActiveSubsystems() = true, want false")
	}

	dir := t.TempDir()
	// Legacy JSON containing "daemon_managed": true loads cleanly without error
	// and drops the removed key on next Save.
	legacyJSON := `{"relay":"legacy.relay:2222","ssh_config":true,"skill":false,"auto_update":true,"daemon_managed":true,"node":{"enabled":true,"shell":"zsh","peer_relay":true,"mdns":false}}`
	if err := os.WriteFile(Path(dir), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy daemon_managed: %v", err)
	}
	if got.Relay != "legacy.relay:2222" || !got.SSHConfig || got.Skill || !got.AutoUpdate || !got.Node.Enabled || got.Node.Shell != "zsh" || !got.Node.PeerRelay || got.Node.MDNS {
		t.Fatalf("Load legacy daemon_managed = %+v, unexpected fields", got)
	}

	if err := Save(dir, got); err != nil {
		t.Fatalf("Save after legacy load: %v", err)
	}
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "daemon_managed") {
		t.Fatalf("Save should drop legacy daemon_managed key:\n%s", raw)
	}

	// HasActiveSubsystems covers Node, Device, and Expose independently.
	pNode := Default()
	pNode.Node.Enabled = true
	if !pNode.HasActiveSubsystems() {
		t.Error("Node.Enabled=true: HasActiveSubsystems() = false, want true")
	}
	pDev := Default()
	pDev.Device.Enabled = true
	if !pDev.HasActiveSubsystems() {
		t.Error("Device.Enabled=true: HasActiveSubsystems() = false, want true")
	}
	pExp := Default()
	pExp.Expose = []ExposeRule{{Name: "web", Target: "127.0.0.1:3000"}}
	if !pExp.HasActiveSubsystems() {
		t.Error("non-empty Expose: HasActiveSubsystems() = false, want true")
	}
}

func TestNodePrefsExtCloneAndHasActiveSubsystems(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	orig := Default()
	orig.Node.Ext = map[string]ExtPrefs{
		"app": {Enabled: true},
	}
	if orig.HasActiveSubsystems() {
		t.Fatal("HasActiveSubsystems() = true when only Node.Ext is enabled, want false")
	}
	cp := orig.Clone()
	cp.Node.Ext["app"] = ExtPrefs{Enabled: false}
	cp.Node.Ext["chat"] = ExtPrefs{Enabled: true}
	if !orig.Node.Ext["app"].Enabled || len(orig.Node.Ext) != 1 {
		t.Fatalf("mutating Clone() mutated original Node.Ext: %+v", orig.Node.Ext)
	}
	if err := Save(dir, orig); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.Node.Ext["app"].Enabled || len(loaded.Node.Ext) != 1 {
		t.Fatalf("loaded Node.Ext = %+v, want {app:{Enabled:true}}", loaded.Node.Ext)
	}
	if loaded.HasActiveSubsystems() {
		t.Fatal("loaded HasActiveSubsystems() = true when only Node.Ext is enabled, want false")
	}
}

func TestNodeExtExcludedFromHasActiveSubsystems(t *testing.T) {
	t.Parallel()

	p := Default()
	p.Node.Enabled = false
	p.Device.Enabled = false
	p.Expose = nil
	p.Node.Ext = map[string]ExtPrefs{
		"app": {Enabled: true},
	}
	if p.HasActiveSubsystems() {
		t.Fatal("HasActiveSubsystems() = true with only Node.Ext enabled, want false")
	}

	// Clone deep-copies Node.Ext.
	cp := p.Clone()
	cp.Node.Ext["app"] = ExtPrefs{Enabled: false}
	if !p.Node.Ext["app"].Enabled {
		t.Fatal("Clone() aliased Node.Ext map")
	}

	// Round-trip through Save/Load preserves Node.Ext while keeping Node.Enabled=false.
	dir := t.TempDir()
	if err := Save(dir, p); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.Node.Ext["app"].Enabled {
		t.Fatalf("loaded.Node.Ext[app].Enabled = false, want true")
	}
	if loaded.HasActiveSubsystems() {
		t.Fatal("loaded.HasActiveSubsystems() = true, want false")
	}
}
