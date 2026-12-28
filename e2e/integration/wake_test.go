package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWakeOfflineNodeE2E exercises the full transparent-wake path with real
// binaries and stock OpenSSH:
//  1. `ssh now@tunnsrv new` mints an enrollment ticket carrying `u: "now"`.
//  2. A fresh node enrolls with `connect --ticket <tk> --name sb-wake` (so
//     `Node.Upstream` is stored as `"now/sb-wake"`), staying offline.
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

	// 3. Dial the offline node via `ssh -J` in a background goroutine (without
	//    touching testing.T off the test goroutine) and have the test goroutine
	//    start the joiner daemon when the upstream signals `touch sb-wake`.
	type cmdOutcome struct {
		stdout, stderr string
		code           int
		err            error
	}
	cmdCtx, cmdCancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cmdCancel()
	cmdDone := make(chan cmdOutcome, 1)
	go func() {
		cmd := boundedCmd(cmdCtx, "ssh", "-F", m.cfg["admin"], "-J", host, "sb-wake", "echo", "woke-ok")
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		switch {
		case err == nil, errors.Is(err, exec.ErrWaitDelay):
			err = nil
		default:
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
				err = nil
			}
		}
		cmdDone <- cmdOutcome{stdout: out.String(), stderr: errb.String(), code: code, err: err}
	}()

	var outcome cmdOutcome
	select {
	case name := <-wakeCh:
		if name != "sb-wake" {
			t.Fatalf("touch node name = %q, want %q", name, "sb-wake")
		}
		m.connect("joiner")
		select {
		case outcome = <-cmdDone:
		case <-t.Context().Done():
			t.Fatalf("ssh -J sb-wake did not finish: %v", t.Context().Err())
		}
	case outcome = <-cmdDone:
		t.Fatalf("ssh -J sb-wake finished before touch arrived: code=%d err=%v stdout=%q stderr=%q",
			outcome.code, outcome.err, outcome.stdout, outcome.stderr)
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for touch: %v", t.Context().Err())
	}

	if outcome.err != nil {
		t.Fatalf("ssh -J sb-wake echo woke-ok: %v (stderr=%q)", outcome.err, outcome.stderr)
	}
	if outcome.code != 0 || strings.TrimSpace(outcome.stdout) != "woke-ok" {
		t.Fatalf("ssh -J sb-wake echo woke-ok = (code=%d, stdout=%q, stderr=%q), want (0, %q)", outcome.code, outcome.stdout, outcome.stderr, "woke-ok")
	}
	if c := touchCalls.Load(); c != 1 {
		t.Fatalf("touch POST count = %d, want 1", c)
	}
}
