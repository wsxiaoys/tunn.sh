package dialcli

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	dialCLITestHelperArg = "-tunn-dialcli-helper="
	dialCLITestHelperEnv = "TUNN_DIALCLI_TEST_HELPER"
	dialCLITestDumpPath  = "TUNN_DIALCLI_TEST_DUMP"
	dialCLITestDonePath  = "TUNN_DIALCLI_TEST_DONE"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], dialCLITestHelperArg) {
		mode := strings.TrimPrefix(os.Args[1], dialCLITestHelperArg)
		os.Exit(runDialCLIArgHelper(mode, os.Args[2:]))
	}
	if mode := os.Getenv(dialCLITestHelperEnv); mode != "" {
		os.Exit(runDialCLIEnvHelper(mode))
	}
	os.Exit(m.Run())
}

// testExe returns the current test binary path for spawning cross-platform
// helper subprocesses without depending on /bin/sh.
func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// splitHelperArgs splits args at the first "--" separator into helper-specific
// params and the trailing ssh argv appended by the production caller.
func splitHelperArgs(args []string) (params, sshArgs []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func appendFileLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(line + "\n")
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func runDialCLIArgHelper(mode string, args []string) int {
	params, sshArgs := splitHelperArgs(args)
	switch mode {
	case "exit":
		if len(params) >= 1 {
			_, _ = os.Stdout.WriteString(params[0])
		}
		return 0
	case "stderr":
		if len(params) >= 1 {
			_, _ = fmt.Fprintln(os.Stderr, params[0])
		}
		return 1
	case "stall":
		for _, a := range sshArgs {
			if a == "-O" {
				return 0
			}
		}
		if len(params) >= 1 && params[0] != "" {
			_, _ = fmt.Fprintln(os.Stderr, params[0])
		}
		time.Sleep(30 * time.Second)
		return 0
	case "env-dump":
		if len(params) < 1 {
			return 2
		}
		if err := os.WriteFile(params[0], []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o644); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if len(params) >= 2 && params[1] != "" {
			_, _ = os.Stdout.WriteString(params[1])
		}
		return 0
	case "controlmaster":
		if len(params) < 2 {
			return 2
		}
		logPath := params[0]
		checkExit, _ := strconv.Atoi(params[1])
		if err := appendFileLine(logPath, strings.Join(sshArgs, " ")); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		for i := 0; i+1 < len(sshArgs); i++ {
			if sshArgs[i] == "-O" {
				switch sshArgs[i+1] {
				case "check":
					return checkExit
				case "exit":
					return 0
				}
			}
		}
		_, _ = os.Stdout.WriteString("SSH-2.0-test\n")
		return 0
	case "sleep":
		d := 30 * time.Second
		if len(params) >= 1 {
			if parsed, err := time.ParseDuration(params[0]); err == nil {
				d = parsed
			}
		}
		time.Sleep(d)
		return 0
	case "signal-stub":
		if len(params) < 2 {
			return 2
		}
		if err := appendFileLine(params[0], "start"); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		d, err := time.ParseDuration(params[1])
		if err != nil {
			return 2
		}
		time.Sleep(d)
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown dialcli test helper mode: %q\n", mode)
		return 2
	}
}

func runDialCLIEnvHelper(mode string) int {
	switch mode {
	case "launch-env-dump":
		dumpPath := os.Getenv(dialCLITestDumpPath)
		donePath := os.Getenv(dialCLITestDonePath)
		if dumpPath == "" || donePath == "" {
			return 2
		}
		if err := os.WriteFile(dumpPath, []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o644); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if err := os.WriteFile(donePath, nil, 0o644); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown dialcli env test helper mode: %q\n", mode)
		return 2
	}
}

// eventually polls cond until it returns true or timeout elapses, using a
// ticker rather than time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}
