package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"tunn.sh/internal/proto"
)

const secretToken = "SECRET-OVIS-BRIDGE-TOKEN"

// fakeOvis serves /api/health like Ovis on a loopback port.
func fakeOvis(t *testing.T, body string) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	return p
}

const ovisHealth = `{"ok":true,"auth":{"required":false,"via":"local"},"version":"0.5.4\u001b[31m"}`

func writeDescriptor(t *testing.T, dir, name string, port, pid int) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"port": port, "pid": pid, "token": secretToken, "birth": 1})
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func testProber(dir string, defaultPort int) *prober {
	p := newProber()
	p.ovisDir, p.ovisPort = dir, defaultPort
	return p
}

func TestProbeOvis(t *testing.T) {
	dir := t.TempDir()
	live := fakeOvis(t, ovisHealth)
	notOvis := fakeOvis(t, `{"ok":true}`) // no auth object
	byDefault := fakeOvis(t, `{"ok":true,"auth":{}}`)

	writeDescriptor(t, dir, "a.json", live, os.Getpid())
	writeDescriptor(t, dir, "dup.json", live, os.Getpid())
	writeDescriptor(t, dir, "not-ovis.json", notOvis, os.Getpid())
	writeDescriptor(t, dir, "dead.json", 1, 999999) // pid not running
	writeDescriptor(t, dir, "x.json.tmp", 2, os.Getpid())
	writeDescriptor(t, dir, "x.json.guard", 3, os.Getpid())
	big := strings.Repeat(" ", maxDescriptor+1) + fmt.Sprintf(`{"port":%d,"pid":%d}`, 4, os.Getpid())
	os.WriteFile(filepath.Join(dir, "big.json"), []byte(big), 0o600)
	other := t.TempDir()
	writeDescriptor(t, other, "target.json", 5, os.Getpid())
	os.Symlink(filepath.Join(other, "target.json"), filepath.Join(dir, "link.json"))

	p := testProber(dir, byDefault)
	if got := p.ovisCandidates(); fmt.Sprint(got) != fmt.Sprint([]int{live, notOvis, byDefault}) &&
		fmt.Sprint(got) != fmt.Sprint([]int{notOvis, live, byDefault}) {
		t.Fatalf("candidates = %v (live %d, notOvis %d, default %d)", got, live, notOvis, byDefault)
	}
	apps := p.Probe(context.Background())
	want := []proto.App{{ID: "ovis", Port: live, Version: "0.5.431m"}, {ID: "ovis", Port: byDefault}}
	if fmt.Sprint(apps) != fmt.Sprint(want) {
		t.Fatalf("apps = %+v, want %+v", apps, want)
	}
	if !p.allows(live) || p.allows(notOvis) || p.allows(22) {
		t.Fatal("allows")
	}
	b, _ := json.Marshal(proto.Msg{Type: proto.TypeCaps, Apps: apps})
	if strings.Contains(string(b), secretToken) {
		t.Fatal("token leaked")
	}
}

// The descriptor type has no token field, so json can never decode it.
func TestDescriptorHasNoToken(t *testing.T) {
	b, _ := json.Marshal(ovisDescriptor{Port: 1, PID: 2})
	if string(b) != `{"port":1,"pid":2}` {
		t.Fatalf("descriptor fields: %s", b)
	}
}

func TestProbeNotify(t *testing.T) {
	dir := t.TempDir()
	p := testProber(dir, 0)
	var (
		mu   sync.Mutex
		seen [][]proto.App
	)
	p.notify(func(a []proto.App) { mu.Lock(); seen = append(seen, a); mu.Unlock() })
	p.Probe(context.Background()) // nothing → nothing, no change
	port := fakeOvis(t, ovisHealth)
	writeDescriptor(t, dir, "a.json", port, os.Getpid())
	p.Probe(context.Background()) // appears
	p.Probe(context.Background()) // same
	os.Remove(filepath.Join(dir, "a.json"))
	p.Probe(context.Background()) // gone
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || len(seen[0]) != 1 || seen[0][0].Port != port || len(seen[1]) != 0 {
		t.Fatalf("notifications = %+v", seen)
	}
}

func TestIsLoopback(t *testing.T) {
	for h, want := range map[string]bool{
		"127.0.0.1": true, "localhost": true, "::1": true, "[::1]": true, "127.1.2.3": true,
		"0.0.0.0": false, "10.0.0.1": false, "example.com": false, "": false,
	} {
		if isLoopback(h) != want {
			t.Errorf("isLoopback(%q) != %v", h, want)
		}
	}
}
