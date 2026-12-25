package prefs

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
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
	if fi.Mode().Perm()&0o444 != 0o444 {
		t.Errorf("mode = %o, want readable 0644", fi.Mode().Perm())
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
	if def.Node.Enabled || def.Node.Shell != "" || def.Node.DirectPort != 0 {
		t.Fatalf("Default().Node = %+v, want zero Enabled/Shell/DirectPort", def.Node)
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
			Enabled:    true,
			Shell:      "tmux new -As main",
			PeerRelay:  false,
			MDNS:       true,
			DirectPort: 41641,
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
