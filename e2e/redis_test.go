package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"tunn.sh/internal/store"
)

// Two server binaries on one Redis (TUNN_REDIS_URL, no --rooms) share their
// rooms: a room created by `ssh` on A is what `ssh … info`
// shows on B, and a member revoked through the store is gone on both.
func TestRedisTwoServers(t *testing.T) {
	mr := miniredis.RunT(t)
	redisURL := "redis://" + mr.Addr()
	dir := t.TempDir()
	key := filepath.Join(dir, "admin")
	run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", "admin@e2e", "-f", key)

	ports := []int{freePort(t), freePort(t)}
	logs := []*syncBuf{{}, {}}
	// A listens for other edges (--edge-addr); B has no inter-edge address.
	edgeAddrs := []string{fmt.Sprintf("127.0.0.1:%d", freePort(t)), ""}
	for i, port := range ports {
		args := []string{"--addr", fmt.Sprintf("127.0.0.1:%d", port),
			"--key", filepath.Join(dir, fmt.Sprintf("host-%d", i)),
			"--public", "tunn.sh"}
		wantEdge := "inter_edge=off"
		if edgeAddrs[i] != "" {
			args = append(args, "--edge-addr", edgeAddrs[i])
			wantEdge = "inter_edge=" + edgeAddrs[i]
		}
		startServer(t, logs[i], port, []string{"TUNN_REDIS_URL=" + redisURL}, args...)
		if !strings.Contains(logs[i].String(), `rooms="redis (TUNN_REDIS_URL)"`) {
			t.Fatalf("server %d did not report the redis store:\n%s", i, logs[i])
		}
		if !strings.Contains(logs[i].String(), wantEdge+"\n") && !strings.Contains(logs[i].String(), wantEdge+" ") {
			t.Fatalf("server %d did not log %q:\n%s", i, wantEdge, logs[i])
		}
		if strings.Contains(logs[i].String(), mr.Addr()) {
			t.Fatalf("server %d logged the redis url:\n%s", i, logs[i])
		}
	}
	ssh := func(port int, tty bool, args ...string) *exec.Cmd {
		base := []string{"-F", "/dev/null", "-i", key, "-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
			"-o", "LogLevel=ERROR", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
			"-p", strconv.Itoa(port)}
		if tty {
			base = append(base, "-tt")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		return boundedCmd(ctx, "ssh", append(append(base, "127.0.0.1"), args...)...)
	}

	// A new key with a pty creates its room on A, then sits in the TUI.
	tui := ssh(ports[0], true)
	stdin, err := tui.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	tui.Stdout, tui.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
	if err := tui.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tui.Process.Kill(); tui.Wait() })
	created := regexp.MustCompile(`msg="room created" room=(\S+)`)
	var roomID string
	for deadline := time.Now().Add(15 * time.Second); roomID == ""; {
		if m := created.FindStringSubmatch(logs[0].String()); m != nil {
			roomID = m[1]
		} else if time.Now().After(deadline) {
			t.Fatalf("A created no room:\n%s", logs[0])
		}
		time.Sleep(50 * time.Millisecond)
	}

	info := func(port int) (string, error) {
		var out, errb bytes.Buffer
		cmd := ssh(port, false, "info")
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return out.String() + errb.String(), err
	}
	out, err := info(ports[1])
	if err != nil || !strings.Contains(out, "room "+roomID+" ") {
		t.Fatalf("B info: %v\n%s", err, out)
	}

	// A second admin, then revoke the first through the shared store: both
	// servers stop admitting the key on their next read.
	st, err := store.OpenRedis(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	_, me, ok, _ := st.Lookup(strings.Join(strings.Fields(string(pub))[:2], " "))
	if !ok {
		t.Fatal("admin key not in redis")
	}
	run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-f", filepath.Join(dir, "other"))
	other, _ := os.ReadFile(filepath.Join(dir, "other.pub"))
	if _, err := st.AddMember(roomID, string(other), "other", store.Access{Kind: store.KindSSH}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RemoveMember(roomID, me.Name); err != nil {
		t.Fatal(err)
	}
	for i, port := range ports {
		if out, err := info(port); err == nil || !strings.Contains(out, "not in a room") {
			t.Fatalf("server %d info after revoke: %v\n%s", i, err, out)
		}
	}
}
