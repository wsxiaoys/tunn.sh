package sysproxy

import (
	"errors"
	"path/filepath"
	"testing"
)

var kdeCfg = filepath.Join("/home/u", ".config", "kioslaverc")

func kdeEnv(extra map[string]string) func(string) string {
	m := map[string]string{"XDG_CURRENT_DESKTOP": "KDE", "HOME": "/home/u"}
	for k, v := range extra {
		m[k] = v
	}
	return envMap(m)
}

// TestLinuxGNOMEApplyFresh configures a clean GNOME session and records state.
func TestLinuxGNOMEApplyFresh(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	g := &fakeGSettings{mode: "none"}

	res, err := applyPacLinux(g, testPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "ubuntu:GNOME"}), lookPathAbsent)
	if err != nil {
		t.Fatalf("applyPacLinux: %v", err)
	}
	if len(res.Applied) != 1 || res.Applied[0] != gnomeProxySchema {
		t.Fatalf("applied = %v", res.Applied)
	}
	if g.mode != "auto" || g.url != testPAC {
		t.Fatalf("gsettings mode=%q url=%q", g.mode, g.url)
	}
	st := mustState(t, statePath)
	if st.Backend != "gnome" || st.PACURL != testPAC {
		t.Fatalf("state = %+v", st)
	}
}

// TestLinuxGNOMEConflictManual refuses to overwrite a manual proxy.
func TestLinuxGNOMEConflictManual(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	g := &fakeGSettings{mode: "manual", url: ""}

	res, err := applyPacLinux(g, testPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathAbsent)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Kind != "manual" {
		t.Fatalf("conflicts = %+v, want one manual conflict", res.Conflicts)
	}
	if called(g.calls, "gsettings", "set") {
		t.Fatal("a manual proxy must not be overwritten")
	}
	if g.mode != "manual" {
		t.Fatalf("mode changed to %q", g.mode)
	}
}

// TestLinuxGNOMEConflictOtherPAC refuses to clobber a different PAC.
func TestLinuxGNOMEConflictOtherPAC(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	g := &fakeGSettings{mode: "auto", url: "http://corp.example/proxy.pac"}

	res, err := applyPacLinux(g, testPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathAbsent)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Kind != "pac" {
		t.Fatalf("conflicts = %+v, want one pac conflict", res.Conflicts)
	}
}

// TestLinuxGNOMEIdempotent re-applies over tunn's own GNOME PAC.
func TestLinuxGNOMEIdempotent(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	g := &fakeGSettings{mode: "auto", url: testPAC}

	res, err := applyPacLinux(g, testPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathAbsent)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 0 || len(res.Applied) != 1 {
		t.Fatalf("res = %+v", res)
	}
}

// TestLinuxGNOMERestore clears our own PAC and skips a repointed one.
func TestLinuxGNOMERestore(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{gnomeProxySchema}, Backend: "gnome"})

	ours := &fakeGSettings{mode: "auto", url: testPAC}
	restored, skipped, err := restorePacGNOME(ours, mustState(t, statePath), statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 || len(skipped) != 0 {
		t.Fatalf("restored=%v skipped=%v", restored, skipped)
	}
	if ours.mode != "none" || ours.url != "" {
		t.Fatalf("gsettings not reset: mode=%q url=%q", ours.mode, ours.url)
	}

	writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{gnomeProxySchema}, Backend: "gnome"})
	other := &fakeGSettings{mode: "auto", url: "http://x/proxy.pac"}
	restored, skipped, err = restorePacGNOME(other, mustState(t, statePath), statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 || len(skipped) != 1 {
		t.Fatalf("restored=%v skipped=%v, want the repointed slot skipped", restored, skipped)
	}
	if other.mode != "auto" {
		t.Fatalf("repointed slot must be untouched, mode=%q", other.mode)
	}
}

// TestLinuxKDEApplySyncsGSettings writes the Plasma config and mirrors it into
// gsettings when the binary is present.
func TestLinuxKDEApplySyncsGSettings(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	k := &fakeKDE{ptype: "0"}

	res, err := applyPacLinux(k, testPAC, statePath, kdeEnv(nil), lookPathFound)
	if err != nil {
		t.Fatalf("applyPacLinux: %v", err)
	}
	if len(res.Applied) != 1 || res.Applied[0] != kdeCfg {
		t.Fatalf("applied = %v, want [%s]", res.Applied, kdeCfg)
	}
	if k.ptype != "2" || k.script != testPAC {
		t.Fatalf("kioslaverc not written: ptype=%q script=%q", k.ptype, k.script)
	}
	if !called(k.calls, "kwriteconfig5", "--file", kdeCfg, "--group", kdeProxyGroup, "--key", "ProxyType", "2") {
		t.Fatalf("missing ProxyType write: %v", k.calls)
	}
	if k.gmode != "auto" || k.gurl != testPAC {
		t.Fatalf("gsettings not synced: mode=%q url=%q", k.gmode, k.gurl)
	}
	if !k.gsettingsTouched() {
		t.Fatal("gsettings should be synced when present")
	}
	if st := mustState(t, statePath); st.Backend != "kde5" {
		t.Fatalf("state backend = %q, want kde5", st.Backend)
	}
}

// TestLinuxKDE6SelectsTools uses the Plasma 6 binaries when the session says so.
func TestLinuxKDE6SelectsTools(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	k := &fakeKDE{ptype: "0"}

	if _, err := applyPacLinux(k, testPAC, statePath, kdeEnv(map[string]string{"KDE_SESSION_VERSION": "6"}), lookPathAbsent); err != nil {
		t.Fatal(err)
	}
	if !called(k.calls, "kreadconfig6", "--file", kdeCfg) {
		t.Fatalf("expected kreadconfig6, got %v", k.calls)
	}
	if !called(k.calls, "kwriteconfig6", "--file", kdeCfg) {
		t.Fatalf("expected kwriteconfig6, got %v", k.calls)
	}
	if called(k.calls, "kwriteconfig5") {
		t.Fatal("must not use the Plasma 5 binary in a Plasma 6 session")
	}
	if st := mustState(t, statePath); st.Backend != "kde6" {
		t.Fatalf("state backend = %q, want kde6", st.Backend)
	}
}

// TestLinuxKDEConflictManualAndPAC refuses manual and other-PAC configurations.
func TestLinuxKDEConflictManualAndPAC(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")

	manual := &fakeKDE{ptype: "1"}
	res, err := applyPacLinux(manual, testPAC, statePath, kdeEnv(nil), lookPathFound)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Kind != "manual" {
		t.Fatalf("manual conflicts = %+v", res.Conflicts)
	}
	if called(manual.calls, "kwriteconfig5", "--file", kdeCfg) {
		t.Fatal("manual config must not be written")
	}

	other := &fakeKDE{ptype: "2", script: "http://corp.example/proxy.pac"}
	res, err = applyPacLinux(other, testPAC, statePath, kdeEnv(nil), lookPathFound)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Kind != "pac" {
		t.Fatalf("pac conflicts = %+v", res.Conflicts)
	}
}

// TestLinuxKDEWithoutGSettings skips the GTK/Chromium mirror when gsettings is
// absent, still writing the Plasma config.
func TestLinuxKDEWithoutGSettings(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	k := &fakeKDE{ptype: "0"}

	if _, err := applyPacLinux(k, testPAC, statePath, kdeEnv(nil), lookPathAbsent); err != nil {
		t.Fatal(err)
	}
	if k.gsettingsTouched() {
		t.Fatal("gsettings must not be called when it is not on PATH")
	}
	if k.script != testPAC {
		t.Fatalf("kioslaverc not written: script=%q", k.script)
	}
}

// TestLinuxKDERestore clears our own Plasma PAC and skips a repointed one.
func TestLinuxKDERestore(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{kdeCfg}, Backend: "kde5"})

	ours := &fakeKDE{ptype: "2", script: testPAC, gmode: "auto", gurl: testPAC}
	restored, skipped, err := restorePacKDE(ours, mustState(t, statePath), statePath, kdeEnv(nil), lookPathFound)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 || len(skipped) != 0 {
		t.Fatalf("restored=%v skipped=%v", restored, skipped)
	}
	if ours.ptype != "0" || ours.script != "" {
		t.Fatalf("kioslaverc not reset: ptype=%q script=%q", ours.ptype, ours.script)
	}
	if ours.gmode != "none" {
		t.Fatalf("gsettings mode = %q, want none", ours.gmode)
	}

	writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{kdeCfg}, Backend: "kde5"})
	other := &fakeKDE{ptype: "2", script: "http://x/proxy.pac"}
	restored, skipped, err = restorePacKDE(other, mustState(t, statePath), statePath, kdeEnv(nil), lookPathFound)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 || len(skipped) != 1 {
		t.Fatalf("restored=%v skipped=%v, want the repointed slot skipped", restored, skipped)
	}
	if other.ptype != "2" {
		t.Fatalf("repointed Plasma config must be untouched, ptype=%q", other.ptype)
	}
}

// TestLinuxUnsupportedDesktop reports Unsupported, without error, for a desktop
// with no PAC backend (standalone WM / headless).
func TestLinuxUnsupportedDesktop(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	for _, desktop := range []string{"", "sway", "i3", "Hyprland"} {
		g := &fakeGSettings{mode: "none"}
		res, err := applyPacLinux(g, testPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": desktop}), lookPathFound)
		if err != nil {
			t.Fatalf("%q: %v", desktop, err)
		}
		if !res.Unsupported || res.UnsupportedReason == "" {
			t.Fatalf("%q: want Unsupported, got %+v", desktop, res)
		}
		if len(g.calls) != 0 {
			t.Fatalf("%q: no command should run, got %v", desktop, g.calls)
		}
	}
}

func TestLinuxSameTunnPACQueryAndCase(t *testing.T) {
	t.Parallel()
	const pacV1 = "http://127.0.0.1:22879/proxy.pac?v=1"
	const pacV2Upper = "HTTP://127.0.0.1:22879/proxy.pac?v=2"

	t.Run("GNOME apply and restore", func(t *testing.T) {
		t.Parallel()
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		g := &fakeGSettings{mode: "auto", url: pacV1}
		res, err := applyPacLinux(g, pacV2Upper, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathFound)
		if err != nil {
			t.Fatalf("applyPacLinux: %v", err)
		}
		if len(res.Conflicts) != 0 || len(res.Applied) != 1 {
			t.Fatalf("applyPacLinux = %+v, want applied without conflicts", res)
		}
		// Simulate PAC version bump before restore.
		g.url = "http://127.0.0.1:22879/proxy.pac?v=3"
		restored, skipped, err := restorePAC(g, statePath, envMap(nil), lookPathFound)
		if err != nil {
			t.Fatalf("restorePAC: %v", err)
		}
		if len(restored) != 1 || len(skipped) != 0 {
			t.Fatalf("restored=%v skipped=%v, want restored", restored, skipped)
		}
		if g.mode != "none" || g.url != "" {
			t.Fatalf("after restore: mode=%q url=%q, want none / empty", g.mode, g.url)
		}
	})

	t.Run("KDE apply and restore", func(t *testing.T) {
		t.Parallel()
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		env := envMap(map[string]string{
			"XDG_CURRENT_DESKTOP": "KDE",
			"KDE_SESSION_VERSION": "6",
			"XDG_CONFIG_HOME":     "/home/u/.config",
		})
		k := &fakeKDE{ptype: "2", script: pacV1}
		res, err := applyPacLinux(k, pacV2Upper, statePath, env, lookPathAbsent)
		if err != nil {
			t.Fatalf("applyPacLinux: %v", err)
		}
		if len(res.Conflicts) != 0 || len(res.Applied) != 1 {
			t.Fatalf("applyPacLinux = %+v, want applied without conflicts", res)
		}
		// Simulate PAC version bump before restore.
		k.script = "http://127.0.0.1:22879/proxy.pac?v=3"
		restored, skipped, err := restorePAC(k, statePath, env, lookPathAbsent)
		if err != nil {
			t.Fatalf("restorePAC: %v", err)
		}
		if len(restored) != 1 || len(skipped) != 0 {
			t.Fatalf("restored=%v skipped=%v, want restored", restored, skipped)
		}
		if k.ptype != "0" || k.script != "" {
			t.Fatalf("after restore: ptype=%q script=%q, want 0 / empty", k.ptype, k.script)
		}
	})
}

func TestLinuxCrashRecoveryPortChangeAndRollback(t *testing.T) {
	const oldPAC = "http://127.0.0.1:22879/proxy.pac"
	const newPAC = "http://127.0.0.1:22881/proxy.pac"

	t.Run("GNOME_port_change_and_rollback", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: oldPAC, Modified: []string{gnomeProxySchema}, Backend: "gnome"})

		g := &fakeGSettings{mode: "auto", url: oldPAC}
		res, err := applyPacLinux(g, newPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathAbsent)
		if err != nil || len(res.Conflicts) != 0 || len(res.Applied) != 1 || g.url != newPAC {
			t.Fatalf("GNOME port change = (%+v, %v, url=%q), want applied %q", res, err, g.url, newPAC)
		}

		// Fresh apply rollback on saveState error.
		hookSaveStateFail(t, errors.New("injected saveState failure"))
		gFresh := &fakeGSettings{mode: "none"}
		if _, err := applyPacLinux(gFresh, newPAC, filepath.Join(t.TempDir(), "web-pac.json"), envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathAbsent); err == nil {
			t.Fatal("expected error on saveState failure")
		}
		if gFresh.mode != "none" || gFresh.url != "" {
			t.Fatalf("GNOME fresh rollback failed: mode=%q url=%q", gFresh.mode, gFresh.url)
		}

		// Port-change rollback restores oldPAC.
		writeStateFile(t, statePath, State{PACURL: oldPAC, Modified: []string{gnomeProxySchema}, Backend: "gnome"})
		gPort := &fakeGSettings{mode: "auto", url: oldPAC}
		if _, err := applyPacLinux(gPort, newPAC, statePath, envMap(map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}), lookPathAbsent); err == nil {
			t.Fatal("expected error on saveState failure")
		}
		if gPort.mode != "auto" || gPort.url != oldPAC {
			t.Fatalf("GNOME port-change rollback failed: mode=%q url=%q, want auto/%q", gPort.mode, gPort.url, oldPAC)
		}
	})

	t.Run("KDE_port_change_and_rollback", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: oldPAC, Modified: []string{kdeCfg}, Backend: "kde5"})

		k := &fakeKDE{ptype: "2", script: oldPAC, gmode: "auto", gurl: oldPAC}
		res, err := applyPacLinux(k, newPAC, statePath, kdeEnv(nil), lookPathFound)
		if err != nil || len(res.Conflicts) != 0 || len(res.Applied) != 1 || k.script != newPAC || k.gurl != newPAC {
			t.Fatalf("KDE port change = (%+v, %v, script=%q, gurl=%q), want applied %q", res, err, k.script, k.gurl, newPAC)
		}

		hookSaveStateFail(t, errors.New("injected saveState failure"))
		kFresh := &fakeKDE{ptype: "0"}
		if _, err := applyPacLinux(kFresh, newPAC, filepath.Join(t.TempDir(), "web-pac.json"), kdeEnv(nil), lookPathFound); err == nil {
			t.Fatal("expected error on saveState failure")
		}
		if kFresh.ptype != "0" || kFresh.script != "" || kFresh.gmode != "none" || kFresh.gurl != "" {
			t.Fatalf("KDE fresh rollback failed: ptype=%q script=%q gmode=%q gurl=%q", kFresh.ptype, kFresh.script, kFresh.gmode, kFresh.gurl)
		}

		writeStateFile(t, statePath, State{PACURL: oldPAC, Modified: []string{kdeCfg}, Backend: "kde5"})
		kPort := &fakeKDE{ptype: "2", script: oldPAC, gmode: "auto", gurl: oldPAC}
		if _, err := applyPacLinux(kPort, newPAC, statePath, kdeEnv(nil), lookPathFound); err == nil {
			t.Fatal("expected error on saveState failure")
		}
		if kPort.ptype != "2" || kPort.script != oldPAC || kPort.gmode != "auto" || kPort.gurl != oldPAC {
			t.Fatalf("KDE port-change rollback failed: ptype=%q script=%q gmode=%q gurl=%q", kPort.ptype, kPort.script, kPort.gmode, kPort.gurl)
		}
	})
}
