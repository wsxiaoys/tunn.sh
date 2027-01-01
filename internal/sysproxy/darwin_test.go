package sysproxy

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

const testPAC = "http://127.0.0.1:22879/proxy.pac"

// TestDarwinListServicesSkipsHeaderAndDisabled pins the -listallnetworkservices
// parsing: the note line and every `*`-prefixed disabled service are dropped.
func TestDarwinListServicesSkipsHeaderAndDisabled(t *testing.T) {
	t.Parallel()
	f := newFakeNetworksetup("Wi-Fi", "Thunderbolt Bridge", "Ethernet")
	f.services["Thunderbolt Bridge"].disabled = true

	got, err := listServicesDarwin(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "Wi-Fi" || got[1] != "Ethernet" {
		t.Fatalf("services = %v, want [Wi-Fi Ethernet]", got)
	}
}

// TestDarwinApplyMultiServiceAndConflict applies PAC to the clean services and
// refuses the one already running a manual proxy.
func TestDarwinApplyMultiServiceAndConflict(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := newFakeNetworksetup("Wi-Fi", "Ethernet", "VPN", "Thunderbolt Bridge")
	f.services["VPN"].web = nsProxy{enabled: true, host: "127.0.0.1", port: "7890"}
	f.services["Thunderbolt Bridge"].disabled = true

	res, err := applyPacDarwin(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacDarwin: %v", err)
	}
	if len(res.Applied) != 2 || res.Applied[0] != "Wi-Fi" || res.Applied[1] != "Ethernet" {
		t.Fatalf("applied = %v, want [Wi-Fi Ethernet]", res.Applied)
	}
	if len(res.Conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want exactly one", res.Conflicts)
	}
	if c := res.Conflicts[0]; c.Target != "VPN" || c.Kind != "http" || !strings.Contains(c.Detail, "7890") {
		t.Fatalf("unexpected conflict %+v", c)
	}

	// The conflicting service must be untouched: no setter ran against it.
	if called(f.calls, networksetupPath, "-setautoproxyurl", "VPN") {
		t.Fatal("VPN must not be modified")
	}
	if f.services["VPN"].pacURL != "" || f.services["VPN"].pacEnabled {
		t.Fatal("VPN PAC slot must be left empty")
	}
	// The disabled service is never even queried.
	if called(f.calls, networksetupPath, "-getwebproxy", "Thunderbolt Bridge") {
		t.Fatal("disabled service must be skipped without inspection")
	}
	// The clean services are now ours.
	for _, svc := range []string{"Wi-Fi", "Ethernet"} {
		if !f.services[svc].pacEnabled || f.services[svc].pacURL != testPAC {
			t.Fatalf("%s not configured: %+v", svc, f.services[svc])
		}
	}

	st := mustState(t, statePath)
	if st.Backend != "darwin" || st.PACURL != testPAC {
		t.Fatalf("state = %+v", st)
	}
	if len(st.Modified) != 2 || st.Modified[0] != "Wi-Fi" || st.Modified[1] != "Ethernet" {
		t.Fatalf("state.Modified = %v", st.Modified)
	}
}

// TestDarwinApplyIdempotent re-applies over tunn's own PAC and must not report a
// conflict (the slot already equals pacURL).
func TestDarwinApplyIdempotent(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := newFakeNetworksetup("Wi-Fi")
	f.services["Wi-Fi"].pacURL = testPAC
	f.services["Wi-Fi"].pacEnabled = true

	res, err := applyPacDarwin(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacDarwin: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("idempotent re-apply produced conflicts: %+v", res.Conflicts)
	}
	if len(res.Applied) != 1 || res.Applied[0] != "Wi-Fi" {
		t.Fatalf("applied = %v", res.Applied)
	}
}

// TestDarwinConflictKinds covers every occupied slot: HTTP, HTTPS, SOCKS and a
// different PAC URL.
func TestDarwinConflictKinds(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := newFakeNetworksetup("ManualHTTP", "ManualHTTPS", "ManualSOCKS", "OtherPAC")
	f.services["ManualHTTP"].web = nsProxy{enabled: true, host: "10.0.0.1", port: "8080"}
	f.services["ManualHTTPS"].secure = nsProxy{enabled: true, host: "10.0.0.1", port: "8443"}
	f.services["ManualSOCKS"].socks = nsProxy{enabled: true, host: "10.0.0.1", port: "1080"}
	f.services["OtherPAC"].pacURL = "http://corp.example/proxy.pac"
	f.services["OtherPAC"].pacEnabled = true

	res, err := applyPacDarwin(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacDarwin: %v", err)
	}
	if len(res.Applied) != 0 {
		t.Fatalf("nothing should be applied, got %v", res.Applied)
	}
	want := map[string]string{
		"ManualHTTP":  "http",
		"ManualHTTPS": "https",
		"ManualSOCKS": "socks",
		"OtherPAC":    "pac",
	}
	if len(res.Conflicts) != len(want) {
		t.Fatalf("conflicts = %+v, want %d", res.Conflicts, len(want))
	}
	for _, c := range res.Conflicts {
		if want[c.Target] != c.Kind {
			t.Errorf("conflict %s: kind=%q detail=%q, want kind %q", c.Target, c.Kind, c.Detail, want[c.Target])
		}
	}
	for _, svc := range []string{"ManualHTTP", "ManualHTTPS", "ManualSOCKS", "OtherPAC"} {
		if called(f.calls, networksetupPath, "-setautoproxyurl", svc) {
			t.Errorf("%s must not be modified", svc)
		}
	}
}

// TestDarwinRestoreMatchingAndChanged restores the service still pointing at our
// PAC and skips the one another tool repointed.
func TestDarwinRestoreMatchingAndChanged(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{"Wi-Fi", "Ethernet"}, Backend: "darwin"})

	f := newFakeNetworksetup("Wi-Fi", "Ethernet")
	f.services["Wi-Fi"].pacURL = testPAC
	f.services["Wi-Fi"].pacEnabled = true
	f.services["Ethernet"].pacURL = "http://other.example/proxy.pac"
	f.services["Ethernet"].pacEnabled = true

	st := mustState(t, statePath)
	restored, skipped, err := restorePacDarwin(f, st, statePath)
	if err != nil {
		t.Fatalf("restorePacDarwin: %v", err)
	}
	if len(restored) != 1 || restored[0] != "Wi-Fi" {
		t.Fatalf("restored = %v, want [Wi-Fi]", restored)
	}
	if len(skipped) != 1 || skipped[0] != "Ethernet" {
		t.Fatalf("skipped = %v, want [Ethernet]", skipped)
	}
	if f.services["Wi-Fi"].pacEnabled {
		t.Fatalf("Wi-Fi AutoProxy should be disabled: %+v", f.services["Wi-Fi"])
	}
	if called(f.calls, networksetupPath, "-setautoproxyurl", "Wi-Fi") {
		t.Fatalf("restorePacDarwin must not call -setautoproxyurl (fails with exit status 4 on macOS): %v", f.calls)
	}
	if !f.services["Ethernet"].pacEnabled || f.services["Ethernet"].pacURL != "http://other.example/proxy.pac" {
		t.Fatalf("Ethernet must be untouched: %+v", f.services["Ethernet"])
	}
	if _, ok, _ := LoadState(statePath); ok {
		t.Fatal("state file should be removed after restore")
	}
}

// TestDarwinRestoreSkipsDisabledSlot leaves a slot alone once it is already off,
// even if the URL field still holds our value.
func TestDarwinRestoreSkipsDisabledSlot(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{"Wi-Fi"}, Backend: "darwin"})

	f := newFakeNetworksetup("Wi-Fi")
	f.services["Wi-Fi"].pacURL = testPAC
	f.services["Wi-Fi"].pacEnabled = false

	st := mustState(t, statePath)
	restored, skipped, err := restorePacDarwin(f, st, statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 || len(skipped) != 1 {
		t.Fatalf("restored=%v skipped=%v, want the disabled slot skipped", restored, skipped)
	}
}

// TestDarwinApplyVersionedSelfPACNotConflict verifies that an existing AutoProxy
// pointing at tunn's own /proxy.pac (with any ?v=N query param) is not treated
// as a conflict when re-applying with a new version, while third-party PAC URLs
// still conflict.
func TestDarwinApplyVersionedSelfPACNotConflict(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := newFakeNetworksetup("Wi-Fi", "Ethernet", "OtherPAC", "OtherPort")
	f.services["Wi-Fi"].pacURL = testPAC
	f.services["Wi-Fi"].pacEnabled = true
	f.services["Ethernet"].pacURL = testPAC + "?v=1"
	f.services["Ethernet"].pacEnabled = true
	f.services["OtherPAC"].pacURL = "http://corp.example/proxy.pac"
	f.services["OtherPAC"].pacEnabled = true
	f.services["OtherPort"].pacURL = "http://127.0.0.1:9999/proxy.pac"
	f.services["OtherPort"].pacEnabled = true

	nextPAC := testPAC + "?v=2"
	res, err := applyPacDarwin(f, nextPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacDarwin: %v", err)
	}
	if len(res.Applied) != 2 || res.Applied[0] != "Wi-Fi" || res.Applied[1] != "Ethernet" {
		t.Fatalf("applied = %v, want [Wi-Fi Ethernet]", res.Applied)
	}
	if len(res.Conflicts) != 2 {
		t.Fatalf("conflicts = %+v, want 2 (OtherPAC, OtherPort)", res.Conflicts)
	}
	for _, svc := range []string{"Wi-Fi", "Ethernet"} {
		if !f.services[svc].pacEnabled || f.services[svc].pacURL != nextPAC {
			t.Fatalf("%s = %+v, want enabled with %s", svc, f.services[svc], nextPAC)
		}
	}
}

// TestDarwinRestoreSkipsMissingServiceAndVersionedSelfPAC verifies that an
// unplugged/removed service in pac-state.json is skipped without aborting
// teardown of the remaining interfaces, and that a versioned self-PAC URL
// still matches on restore without calling -setautoproxyurl "".
func TestDarwinRestoreSkipsMissingServiceAndVersionedSelfPAC(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	writeStateFile(t, statePath, State{
		PACURL:   testPAC + "?v=1",
		Modified: []string{"USB Ethernet", "Wi-Fi"},
		Backend:  "darwin",
	})

	// "USB Ethernet" was unplugged and is no longer listed by networksetup.
	f := newFakeNetworksetup("Wi-Fi")
	f.services["Wi-Fi"].pacURL = testPAC + "?v=2"
	f.services["Wi-Fi"].pacEnabled = true

	st := mustState(t, statePath)
	restored, skipped, err := restorePacDarwin(f, st, statePath)
	if err != nil {
		t.Fatalf("restorePacDarwin: %v", err)
	}
	if len(restored) != 1 || restored[0] != "Wi-Fi" {
		t.Fatalf("restored = %v, want [Wi-Fi]", restored)
	}
	if len(skipped) != 1 || skipped[0] != "USB Ethernet" {
		t.Fatalf("skipped = %v, want [USB Ethernet]", skipped)
	}
	if f.services["Wi-Fi"].pacEnabled {
		t.Fatalf("Wi-Fi should be disabled: %+v", f.services["Wi-Fi"])
	}
	if called(f.calls, networksetupPath, "-setautoproxyurl") {
		t.Fatalf("restorePacDarwin must never invoke -setautoproxyurl: %v", f.calls)
	}
	if _, ok, _ := LoadState(statePath); ok {
		t.Fatal("state file should be removed after restore")
	}
}

func TestDarwinCrashRecoveryPortChangeAndRollback(t *testing.T) {
	const oldPAC = "http://127.0.0.1:22879/proxy.pac"
	const newPAC = "http://127.0.0.1:22881/proxy.pac"

	t.Run("port_change_replaces_owned_and_keeps_foreign_conflict", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: oldPAC, Modified: []string{"Wi-Fi"}, Backend: "darwin"})

		f := newFakeNetworksetup("Wi-Fi", "OtherPAC")
		f.services["Wi-Fi"].pacURL = oldPAC
		f.services["Wi-Fi"].pacEnabled = true
		f.services["OtherPAC"].pacURL = "http://corp.example/proxy.pac"
		f.services["OtherPAC"].pacEnabled = true

		res, err := applyPacDarwin(f, newPAC, statePath)
		if err != nil {
			t.Fatalf("applyPacDarwin: %v", err)
		}
		if len(res.Applied) != 1 || res.Applied[0] != "Wi-Fi" {
			t.Fatalf("applied = %v, want [Wi-Fi]", res.Applied)
		}
		if len(res.Conflicts) != 1 || res.Conflicts[0].Target != "OtherPAC" {
			t.Fatalf("conflicts = %+v, want OtherPAC", res.Conflicts)
		}
		if f.services["Wi-Fi"].pacURL != newPAC || !f.services["Wi-Fi"].pacEnabled {
			t.Fatalf("Wi-Fi = %+v, want %s enabled", f.services["Wi-Fi"], newPAC)
		}
	})

	t.Run("saveState_failure_rolls_back_fresh_and_port_change", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: oldPAC, Modified: []string{"Wi-Fi"}, Backend: "darwin"})
		hookSaveStateFail(t, errors.New("injected saveState failure"))

		f := newFakeNetworksetup("Wi-Fi", "Ethernet")
		f.services["Wi-Fi"].pacURL = oldPAC
		f.services["Wi-Fi"].pacEnabled = true

		res, err := applyPacDarwin(f, newPAC, statePath)
		if err == nil {
			t.Fatal("applyPacDarwin unexpectedly succeeded on saveState error")
		}
		if len(res.Applied) != 0 {
			t.Fatalf("res.Applied = %v, want empty", res.Applied)
		}
		if !f.services["Wi-Fi"].pacEnabled || f.services["Wi-Fi"].pacURL != oldPAC {
			t.Fatalf("Wi-Fi not restored to prev PAC: %+v", f.services["Wi-Fi"])
		}
		if f.services["Ethernet"].pacEnabled {
			t.Fatalf("freshly enabled Ethernet not rolled back: %+v", f.services["Ethernet"])
		}
	})
}
