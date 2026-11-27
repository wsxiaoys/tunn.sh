package node

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

func TestNestingEnv(t *testing.T) {
	drop := []string{"TUNN_SSH", "TUNN_CACHE", "TERM", "TMUX", "TMUX_PANE",
		"STY", "WINDOW", "WINDOWNAME", "HERDR_SOCKET_PATH", "HERDR_ANYTHING",
		"ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID",
		"REX_BLOCK", "REX_SERVER", "REX_BIN_DIR", "REX_ANYTHING"}
	for _, k := range drop {
		if !nestingEnv(k) {
			t.Errorf("nestingEnv(%q) = false, want true", k)
		}
	}
	keep := []string{"PATH", "HOME", "LANG", "TERM_PROGRAM", "STYLE", "WINDOWS"}
	for _, k := range keep {
		if nestingEnv(k) {
			t.Errorf("nestingEnv(%q) = true, want false", k)
		}
	}
}

func TestProgramName(t *testing.T) {
	cases := map[string]string{
		"tmux":                 "tmux",
		"/usr/bin/tmux":        "tmux",
		"tmux new -A -s main":  "tmux",
		"herdr --session work": "herdr",
		"rex":                  "rex",
		"rex --session work":   "rex",
		"  zellij  ":           "zellij",
		"":                     "",
	}
	for in, want := range cases {
		if got := programName(in); got != want {
			t.Errorf("programName(%q) = %q, want %q", in, got, want)
		}
	}
}

// withRun replaces the command runner for one test.
func withRun(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runContext
	runContext = fn
	t.Cleanup(func() { runContext = old })
}

func TestMuxerCwdTmuxTargetsClient(t *testing.T) {
	work := t.TempDir()
	var gotName string
	var gotArgs []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		if name == "ps" {
			return []byte("ttys003\n"), nil
		}
		return []byte(work + "\n"), nil
	})
	if got := muxerCwd(context.Background(), term{pid: 42, shell: "tmux new -A -s main"}); got != work {
		t.Fatalf("muxerCwd = %q, want %q", got, work)
	}
	if gotName != "tmux" {
		t.Fatalf("ran %q, want tmux", gotName)
	}
	if want := "display-message -p -c /dev/ttys003 #{pane_current_path}"; strings.Join(gotArgs, " ") != want {
		t.Errorf("args = %q, want %q", strings.Join(gotArgs, " "), want)
	}
}

func TestMuxerCwdNoMuxer(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		t.Fatalf("ran %q unexpectedly", name)
		return nil, nil
	})
	// pid 0: no process to name, so the registry reads nothing.
	if got := muxerCwd(context.Background(), term{shell: "bash -l"}); got != "" {
		t.Fatalf("muxerCwd = %q, want none", got)
	}
}

func TestMuxerCwdMuxerFailureFallsThrough(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	})
	if got := muxerCwd(context.Background(), term{pid: 42, shell: "tmux"}); got != "" {
		t.Fatalf("muxerCwd = %q, want none after a failed query", got)
	}
}

func TestHerdrPaneCwd(t *testing.T) {
	work := t.TempDir()
	out := []byte(`{"id":"cli:pane:current","result":{"pane":{"cwd":"/nope","foreground_cwd":` +
		strconv.Quote(work) + `,"focused":true},"type":"pane_current"}}`)
	if got := herdrPaneCwd(out); got != work {
		t.Fatalf("herdrPaneCwd = %q, want %q", got, work)
	}
	if got := herdrPaneCwd([]byte("not json")); got != "" {
		t.Fatalf("herdrPaneCwd(bad) = %q, want none", got)
	}
}

func TestZellijPaneCwd(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()
	out := []byte(`{"panes":[{"is_focused":false,"pane_cwd":` + strconv.Quote(other) +
		`},{"is_focused":true,"pane_cwd":` + strconv.Quote(work) + `}]}`)
	if got := zellijPaneCwd(out); got != work {
		t.Fatalf("zellijPaneCwd = %q, want %q", got, work)
	}
	if got := zellijPaneCwd([]byte("not json")); got != "" {
		t.Fatalf("zellijPaneCwd(bad) = %q, want none", got)
	}
}

func TestRexPaneCwd(t *testing.T) {
	work := t.TempDir()
	// The process reply names the foreground process's folder.
	process := []byte(`{"foreground":{"name":"vim","cwd":` + strconv.Quote(work) +
		`,"pid":123},"ancestors":[]}`)
	if got := rexPaneCwd(process); got != work {
		t.Fatalf("rexPaneCwd = %q, want %q", got, work)
	}
	// The pwd reply is a file:// URL of the folder the terminal reported.
	pwd := []byte(strconv.Quote("file://host" + work))
	if got := rexPaneCwd(pwd); got != work {
		t.Fatalf("rexPaneCwd(pwd) = %q, want %q", got, work)
	}
	// A result wrapper and a bare path both read.
	wrapped := []byte(`{"result":{"cwd":` + strconv.Quote(work) + `}}`)
	if got := rexPaneCwd(wrapped); got != work {
		t.Fatalf("rexPaneCwd(result) = %q, want %q", got, work)
	}
	if got := rexPaneCwd([]byte(strconv.Quote(work))); got != work {
		t.Fatalf("rexPaneCwd(string) = %q, want %q", got, work)
	}
	if got := rexPaneCwd([]byte("not json")); got != "" {
		t.Fatalf("rexPaneCwd(bad) = %q, want none", got)
	}
	// A folder that is not there is no answer.
	if got := rexPaneCwd([]byte(`{"cwd":"/nope/nowhere"}`)); got != "" {
		t.Fatalf("rexPaneCwd(missing) = %q, want none", got)
	}
}

func TestRexCwdPwdFallback(t *testing.T) {
	work := t.TempDir()
	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := name + " " + strings.Join(args, " ")
		ran = append(ran, call)
		if call == "rex block call pwd" {
			return []byte(strconv.Quote("file://host" + work)), nil
		}
		return []byte(`{"foreground":{"cwd":"/nope/nowhere"}}`), nil
	})
	if got := rexCwd(context.Background(), term{}); got != work {
		t.Fatalf("rexCwd = %q, want %q", got, work)
	}
	want := []string{"rex block call process", "rex block call pwd"}
	if strings.Join(ran, ", ") != strings.Join(want, ", ") {
		t.Fatalf("ran %q, want %q", ran, want)
	}
}
