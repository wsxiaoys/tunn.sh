package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestWakeOfflineNodeE2E exercises the full transparent-wake path with real
// binaries and stock OpenSSH:
//  1. `ssh now@tunnsrv new` mints an enrollment ticket carrying `u: "now"`.
//  2. A fresh node enrolls with `connect --ticket <tk> --name sb-wake` (so
//     `Node.Upstream` is stored as `"now"`), staying offline.
//  3. `ssh -J tunnsrv sb-wake echo woke-ok` triggers a signed POST /v1/exec
//     with args `["touch", "sb-wake"]`, the test upstream starts the node
//     daemon and returns 200 OK, and the caller's command succeeds transparently.
func TestWakeOfflineNodeE2E(t *testing.T) {
	t.Parallel()

	type execReq struct {
		User   string   `json:"user"`
		RoomID string   `json:"room_id"`
		Ticket string   `json:"ticket"`
		Args   []string `json:"args"`
	}

	var (
		mu         sync.Mutex
		mintedTk   string
		touchCalls atomic.Int32
		wakeCh     = make(chan string, 1)
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req execReq
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.Args) > 0 && req.Args[0] == "new" {
			mu.Lock()
			mintedTk = req.Ticket
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "created\n")
			return
		}
		if len(req.Args) == 2 && req.Args[0] == "touch" {
			touchCalls.Add(1)
			select {
			case wakeCh <- req.Args[1]:
			default:
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "unexpected args", http.StatusBadRequest)
	}))
	t.Cleanup(upstream.Close)

	m := newMeshOpts(t, func(ms []member) []member { return ms }, false,
		"--exec-upstreams", fmt.Sprintf(`{"now":%q}`, upstream.URL))

	// 1. Mint a ticket via the exec upstream (`now@tunnsrv new`).
	res := m.run("admin", "ssh", "", "now@"+host, "new")
	if res.code != 0 || strings.TrimSpace(res.stdout) != "created" {
		t.Fatalf("now@tunnsrv new = (code=%d, stdout=%q, stderr=%q), want (0, %q)", res.code, res.stdout, res.stderr, "created")
	}
	mu.Lock()
	tk := mintedTk
	mu.Unlock()
	if !strings.HasPrefix(tk, "tk_") {
		t.Fatalf("minted ticket = %q, want tk_ prefix", tk)
	}

	// 2. Enroll `joiner` with that ticket (do not start the daemon yet so it
	//    starts offline with Upstream="now").
	res = m.run("joiner", "ssh", "", host, "connect", "--ticket", tk, "--name", "sb-wake")
	if res.code != 0 {
		t.Fatalf("connect --ticket = (code=%d, stdout=%q, stderr=%q)", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stdout, "# node name: sb-wake\n") {
		t.Fatalf("connect --ticket output missing node name comment:\n%s", res.stdout)
	}
	if !strings.Contains(res.stdout, `exec "$bin" connect --relay`) {
		t.Fatalf("connect --ticket output missing bootstrapper exec:\n%s", res.stdout)
	}

	// 3. When upstream receives `touch sb-wake`, start the joiner daemon.
	go func() {
		name := <-wakeCh
		if name == "sb-wake" {
			m.connect("joiner")
		}
	}()

	// 4. Dial the offline node via `ssh -J` and run a real command on it.
	res = m.run("admin", "ssh", "", "-J", host, "sb-wake", "echo", "woke-ok")
	if res.code != 0 || strings.TrimSpace(res.stdout) != "woke-ok" {
		t.Fatalf("ssh -J sb-wake echo woke-ok = (code=%d, stdout=%q, stderr=%q), want (0, %q)", res.code, res.stdout, res.stderr, "woke-ok")
	}
	if c := touchCalls.Load(); c != 1 {
		t.Fatalf("touch POST count = %d, want 1", c)
	}
}
