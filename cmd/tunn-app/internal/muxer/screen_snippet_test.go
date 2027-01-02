package muxer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func TestAllRegisteredMuxersImplementScreenCapturer(t *testing.T) {
	t.Parallel()
	for _, p := range All() {
		if _, ok := p.Muxer.(ScreenCapturer); !ok {
			t.Errorf("registered muxer %q does not implement ScreenCapturer", p.Name())
		}
	}
	// CaptureScreen helper returns "", nil on nil muxer.
	if got, err := CaptureScreen(context.Background(), nil, Query{}, "t1"); err != nil || got != "" {
		t.Errorf("CaptureScreen(nil) = (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestCleanScreenSnippetClaudeCodePermission(t *testing.T) {
	t.Parallel()
	raw := "" +
		"\x1b[2m╭────────────────────────────────────────────────────────────╮\x1b[0m\r\n" +
		"\x1b[1m│ Bash command                                              │\x1b[0m\r\n" +
		"│   git push --force-with-lease origin feat/alert-snippet   │\r\n" +
		"├────────────────────────────────────────────────────────────┤\r\n" +
		"│ Do you want to proceed?                                   │\r\n" +
		"│ \x1b[36m❯ 1. Yes\x1b[0m                                                  │\r\n" +
		"│   2. Yes, allow during this session                       │\r\n" +
		"│   3. No, tell Claude what to do                           │\r\n" +
		"╰────────────────────────────────────────────────────────────╯\r\n" +
		"\x1b[2mEsc to cancel · Tab to amend · ctrl+e to explain\x1b[0m\r\n" +
		"\x1b[2mOpus 4.6 | 42% ctx | ~/Projects/tunn.sh\x1b[0m\r\n" +
		"\r\n"

	got := CleanScreenSnippet(raw, 5, 300)
	want := strings.Join([]string{
		"git push --force-with-lease origin feat/alert-snippet",
		"Do you want to proceed?",
		"❯ 1. Yes",
		"2. Yes, allow during this session",
		"3. No, tell Claude what to do",
	}, "\n")
	if got != want {
		t.Fatalf("CleanScreenSnippet:\ngot:\n%s\n\nwant:\n%s", got, want)
	}
	if len(got) > 300 {
		t.Errorf("len(got) = %d > 300", len(got))
	}
}

func TestCleanScreenSnippetClaudeMultiChoiceQuestion(t *testing.T) {
	t.Parallel()
	raw := "\x1b]0;claude\x07" +
		"────────────────────────────────────────\n" +
		"Which migration strategy should we use?\n" +
		"❯ 1. Zero-downtime dual-write\n" +
		"  2. Maintenance window swap\n" +
		"  3. Skip for now\n" +
		"────────────────────────────────────────\n" +
		"Enter to select · ↑/↓ to navigate · Esc to cancel\n" +
		"❯\n"

	got := CleanScreenSnippet(raw, 5, 300)
	want := strings.Join([]string{
		"Which migration strategy should we use?",
		"❯ 1. Zero-downtime dual-write",
		"2. Maintenance window swap",
		"3. Skip for now",
	}, "\n")
	if got != want {
		t.Fatalf("CleanScreenSnippet:\ngot:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestCleanScreenSnippetCodexPiOpenCodeFootersAndANSI(t *testing.T) {
	t.Parallel()
	raw := "" +
		"\x1b[31mFAIL\x1b[0m internal/node/alert_test.go:84\n" +
		"expected envelope size <= 8192, got 9042\n" +
		"exit status 1\n" +
		"━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━\n" +
		"\x1b_app-meta\x1b\\? for shortcuts\n" +
		"⏵⏵ accept edits on (shift+tab to cycle)\n" +
		"gpt-5.4 · 85% context left · ~/repo\n"

	got := CleanScreenSnippet(raw, 5, 300)
	want := strings.Join([]string{
		"FAIL internal/node/alert_test.go:84",
		"expected envelope size <= 8192, got 9042",
		"exit status 1",
	}, "\n")
	if got != want {
		t.Fatalf("CleanScreenSnippet:\ngot:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestCleanScreenSnippetPreservesRealErrorWithPercent(t *testing.T) {
	t.Parallel()
	raw := "Error: 42% packet loss on eth0\nRetry connection? [y/N]\n"
	got := CleanScreenSnippet(raw, 5, 300)
	want := "Error: 42% packet loss on eth0\nRetry connection? [y/N]"
	if got != want {
		t.Fatalf("CleanScreenSnippet:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestCleanScreenSnippetUTF8TruncationCJKAndEmoji(t *testing.T) {
	t.Parallel()
	raw := strings.Join([]string{
		"🚀 部署确认：是否执行生产环境数据库迁移脚本？",
		"1. 确认执行生产环境迁移脚本（包含回滚快照）",
		"2. 仅在预发布环境执行验证并输出报告",
		"3. 取消操作并返回终端提示符",
	}, "\n")

	for _, capBytes := range []int{2, 3, 10, 40, 80, 120} {
		got := CleanScreenSnippet(raw, 5, capBytes)
		if !utf8.ValidString(got) {
			t.Fatalf("cap=%d produced invalid UTF-8: %q", capBytes, got)
		}
		if len(got) > capBytes {
			t.Fatalf("cap=%d len(got)=%d > %d: %q", capBytes, len(got), capBytes, got)
		}
		if capBytes >= 10 && !strings.HasSuffix(got, "…") {
			t.Errorf("cap=%d expected ellipsis suffix, got %q", capBytes, got)
		}
	}
}

func TestCleanScreenSnippetEmptyAndPureBorders(t *testing.T) {
	t.Parallel()
	cases := []string{
		"",
		"   \n\t\r\n   ",
		"────────────────────\n╭────────╮\n│        │\n╰────────╯\n=====\n-----",
		"\x1b[2J\x1b[H\x1b[32m\x1b[0m",
		"? for shortcuts\nOpus 4.6 | 12% ctx | ~/repo\n❯\n",
	}
	for i, raw := range cases {
		if got := CleanScreenSnippet(raw, 5, 300); got != "" {
			t.Errorf("case %d: got %q, want empty", i, got)
		}
	}
	if got := CleanScreenSnippet("hello", 0, 300); got != "" {
		t.Errorf("maxLines=0: got %q, want empty", got)
	}
	if got := CleanScreenSnippet("hello", 5, 0); got != "" {
		t.Errorf("maxBytes=0: got %q, want empty", got)
	}
}

func TestHerdrCaptureScreen(t *testing.T) {
	cases := []struct {
		name     string
		readOut  string
		wantText string
		unitID   string
		wantPane string
	}{
		{
			name:     "json_result_read_text",
			unitID:   "pane-1",
			wantPane: "pane-1",
			readOut:  `{"result":{"type":"pane_read","read":{"pane_id":"pane-1","text":"Do you want to proceed?\n1. Yes\n2. No\n"}}}`,
			wantText: "Do you want to proceed?\n1. Yes\n2. No\n",
		},
		{
			name:     "json_result_flat_text",
			unitID:   "pane-1",
			wantPane: "pane-1",
			readOut:  `{"result":{"text":"Approve git push?\n"}}`,
			wantText: "Approve git push?\n",
		},
		{
			name:     "plain_text_fallback",
			unitID:   "unknown-pane",
			wantPane: "unknown-pane",
			readOut:  "plain screen line 1\nplain screen line 2\n",
			wantText: "plain screen line 1\nplain screen line 2\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				call := name + " " + strings.Join(args, " ")
				switch call {
				case "herdr pane list":
					return []byte(`{"result":{"panes":[{"pane_id":"pane-1","terminal_id":"term-1","tab_id":"tab-1"}]}}`), nil
				case "herdr pane read " + tc.wantPane + " --source recent-unwrapped --format text --lines 20":
					return []byte(tc.readOut), nil
				default:
					t.Errorf("unexpected command: %s", call)
					return nil, errors.New("unexpected " + call)
				}
			})
			got, err := (herdrMuxer{}).CaptureScreen(context.Background(), Query{Shell: "herdr"}, tc.unitID)
			if err != nil {
				t.Fatalf("CaptureScreen err = %v", err)
			}
			if got != tc.wantText {
				t.Errorf("got %q, want %q", got, tc.wantText)
			}
		})
	}
}

func TestTuiosCaptureScreen(t *testing.T) {
	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, name+" "+strings.Join(args, " "))
		return []byte("Do you want to proceed?\n❯ 1. Yes\n"), nil
	})

	got, err := (tuiosMuxer{}).CaptureScreen(context.Background(), Query{Shell: "tuios attach work"}, "win-7")
	if err != nil {
		t.Fatalf("CaptureScreen err = %v", err)
	}
	if !strings.Contains(got, "1. Yes") {
		t.Errorf("got %q, want 1. Yes", got)
	}
	if len(ran) != 1 || ran[0] != "tuios capture-pane -s work -w win-7 --trim --unwrap" {
		t.Errorf("ran = %v", ran)
	}

	ran = nil
	_, err = (tuiosMuxer{}).CaptureScreen(context.Background(), Query{Shell: "tuios attach"}, "win-9")
	if err != nil {
		t.Fatalf("CaptureScreen no-session err = %v", err)
	}
	if len(ran) != 1 || ran[0] != "tuios capture-pane -w win-9 --trim --unwrap" {
		t.Errorf("ran (no session) = %v", ran)
	}
}

func TestZellijCaptureScreenPicksWinningAlertablePane(t *testing.T) {
	listJSON := `[
		{"id": 0, "tab_id": 1, "is_plugin": true, "is_focused": true, "program_status": [{"state": "Blocked", "kind": "Permission"}]},
		{"id": 2, "tab_id": 1, "is_plugin": false, "is_focused": true, "program_status": [{"state": "Working"}]},
		{"id": 5, "tab_id": 1, "is_plugin": false, "is_focused": false, "program_status": [{"state": "Error", "msg": "failed"}]},
		{"id": 7, "tab_id": 1, "is_plugin": false, "is_focused": false, "program_status": [{"state": "Blocked", "kind": "Permission", "msg": "Allow?"}]},
		{"id": 9, "tab_id": 2, "is_plugin": false, "is_focused": false, "program_status": [{"state": "Working"}]},
		{"id": 10, "tab_id": 2, "is_plugin": false, "is_focused": true, "program_status": [{"state": "Working"}]}
	]`

	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := name + " " + strings.Join(args, " ")
		ran = append(ran, call)
		switch call {
		case "zellij -s work action list-panes --json":
			return []byte(listJSON), nil
		case "zellij -s work action dump-screen -p terminal_7":
			return []byte("Allow git push?\n1. Yes\n2. No\n"), nil
		case "zellij -s work action dump-screen -p terminal_10":
			return []byte("focused pane output\n"), nil
		default:
			t.Errorf("unexpected command: %s", call)
			return nil, errors.New("unexpected " + call)
		}
	})

	// Tab 1: blocked pane (id=7) beats focused working pane (id=2), error pane (id=5), and plugin pane (id=0).
	got, err := (zellijMuxer{}).CaptureScreen(context.Background(), Query{Shell: "zellij attach -c work"}, "1")
	if err != nil {
		t.Fatalf("CaptureScreen tab 1 err = %v", err)
	}
	if !strings.Contains(got, "Allow git push?") {
		t.Errorf("got %q, want Allow git push?", got)
	}

	// Tab 2: tie on non-alertable status breaks by Focused (id=10 over id=9).
	got, err = (zellijMuxer{}).CaptureScreen(context.Background(), Query{Shell: "zellij attach -c work"}, "2")
	if err != nil {
		t.Fatalf("CaptureScreen tab 2 err = %v", err)
	}
	if strings.TrimSpace(got) != "focused pane output" {
		t.Errorf("got %q, want focused pane output", got)
	}
}

func TestHCCaptureScreenViaHub(t *testing.T) {
	srv := startFakeHCServer(t, muxertest.HCTerminal{
		Address: "t1",
		State:   "live",
		Status:  &muxertest.HCStatus{State: "blocked", Kind: "permission", Msg: "Allow push?"},
	})
	srv.SetScreen("t1", "Bash: git push origin main\n❯ 1. Yes\n  2. No\n")

	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
	forbidSubprocess(t)

	got, err := (hcMuxer{}).CaptureScreen(context.Background(), Query{Shell: "hc attach"}, "t1")
	if err != nil {
		t.Fatalf("hc CaptureScreen err = %v", err)
	}
	if !strings.Contains(got, "git push origin main") {
		t.Errorf("got %q, want git push origin main", got)
	}

	reqs := srv.ReadReqs()
	if len(reqs) != 1 || reqs[0].Terminal != "t1" || reqs[0].Lines != 0 {
		t.Errorf("readReqs = %+v, want [{Terminal:t1 Lines:0}]", reqs)
	}
}

func TestRexCaptureScreenSingleAndLargeTailWindow(t *testing.T) {
	srv := newFakeRexServer(t)
	srv.SetSessions(&muxertest.FakeRexSession{
		SessionID: "s1",
		Label:     "main",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "b1", Label: "claude", CreatorName: rexTerminalCreator},
			{BlockID: "b2", Label: "big-log", CreatorName: rexTerminalCreator},
		},
	})
	withEnviron(t, []string{"REX_SERVER=" + srv.SockPath})

	var blobOffsets []int
	srv.SetRPCHook(func(_ string, method string, payload map[string]any) (bool, any, any) {
		switch method {
		case "com.superlogical.terminal.format":
			blockID, _ := payload["block_id"].(string)
			args, _ := payload["args"].(map[string]any)
			if args["format"] != "text" || args["trim"] != true || args["unwrap"] != true {
				t.Errorf("unexpected format args: %+v", args)
			}
			if blockID == "b1" {
				return true, map[string]any{
					"content": "Approve deploy?\n❯ 1. Yes\n  2. No\n",
					"eof":     true,
					"id":      0,
					"total":   34,
				}, nil
			}
			if blockID == "b2" {
				return true, map[string]any{
					"content": strings.Repeat("old scrollback line\n", 50),
					"eof":     false,
					"id":      42,
					"total":   100000,
				}, nil
			}
		case "com.superlogical.terminal.blob_read":
			args, _ := payload["args"].(map[string]any)
			if off, ok := args["offset"].(float64); ok {
				blobOffsets = append(blobOffsets, int(off))
			}
			return true, map[string]any{
				"data":  "partial-mid-line\nError: dial tcp 10.0.0.5:5432: connection refused\nexit status 1\n",
				"eof":   true,
				"total": 100000,
			}, nil
		}
		return false, nil, nil
	})

	// Single-chunk capture on b1.
	got, err := (rexMuxer{}).CaptureScreen(context.Background(), Query{Shell: "rex attach"}, "b1")
	if err != nil {
		t.Fatalf("rex CaptureScreen b1 err = %v", err)
	}
	if !strings.Contains(got, "Approve deploy?") {
		t.Errorf("b1 got %q", got)
	}

	// Large scrollback on b2: must jump directly to total - 16384 and trim the partial leading line.
	got2, err := (rexMuxer{}).CaptureScreen(context.Background(), Query{Shell: "rex attach"}, "b2")
	if err != nil {
		t.Fatalf("rex CaptureScreen b2 err = %v", err)
	}
	if strings.Contains(got2, "partial-mid-line") {
		t.Errorf("expected partial leading line trimmed, got %q", got2)
	}
	if !strings.Contains(got2, "connection refused") {
		t.Errorf("b2 got %q, want connection refused", got2)
	}
	wantOffset := 100000 - rexCaptureMaxBytes
	if len(blobOffsets) != 1 || blobOffsets[0] != wantOffset {
		t.Errorf("blobOffsets = %v, want [%d]", blobOffsets, wantOffset)
	}
}

func TestHerdrPaneReadParseRejectsNullTextAndErrorJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "null text in nested read",
			in:   `{"result":{"type":"pane_read","read":{"pane_id":"p1","text":null}}}`,
			want: "",
		},
		{
			name: "omitted text in result",
			in:   `{"result":{"type":"pane_read","read":{"pane_id":"p1"}}}`,
			want: "",
		},
		{
			name: "json error envelope",
			in:   `{"error":{"code":"not_found","message":"pane gone"}}`,
			want: "",
		},
		{
			name: "valid plain text starting with brace",
			in:   "{not json at all\n❯ 1. Yes\n",
			want: "{not json at all\n❯ 1. Yes\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := herdrPaneReadParse([]byte(tc.in)); got != tc.want {
				t.Errorf("herdrPaneReadParse(%s) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRexTrimPartialLeadingLineMultiByteWithoutNewline(t *testing.T) {
	t.Parallel()
	// Slice in the middle of a 3-byte Chinese rune ("中" = 0xE4 0xB8 0xAD) with no newline.
	raw := "中" + "确认部署"
	mid := raw[1:] // starts on UTF-8 continuation bytes 0xB8 0xAD
	got := rexTrimPartialLeadingLine(mid)
	if !utf8.ValidString(got) {
		t.Fatalf("rexTrimPartialLeadingLine returned invalid UTF-8: %x", []byte(got))
	}
	if got != "确认部署" {
		t.Errorf("got %q, want %q", got, "确认部署")
	}
}

func TestCleanScreenSnippetPreservesErrorWithTokensAndLongCommandChoices(t *testing.T) {
	t.Parallel()
	// Error line containing separator + "tokens" must NOT be mistaken for a status bar.
	errScreen := "Running request...\nError: 401 | invalid tokens\n"
	gotErr := CleanScreenSnippet(errScreen, 5, 300)
	if !strings.Contains(gotErr, "Error: 401 | invalid tokens") {
		t.Errorf("legitimate token error stripped: %q", gotErr)
	}
	// Real status bar with numeric token count IS stripped.
	statusScreen := "Approve action?\n❯ 1. Yes\nclaude-opus-4-6 | 42.1k tokens | ~/repo\n"
	gotStatus := CleanScreenSnippet(statusScreen, 5, 300)
	if strings.Contains(gotStatus, "42.1k tokens") {
		t.Errorf("status bar not stripped: %q", gotStatus)
	}
	if !strings.Contains(gotStatus, "1. Yes") {
		t.Errorf("expected prompt preserved: %q", gotStatus)
	}

	// Very long unwrapped command on line 1 must not crowd out trailing choices.
	longCmd := "Bash: curl -X POST https://api.example.com/v1/deployments " + strings.Repeat("--header 'X-Meta: value' ", 15)
	menu := strings.Join([]string{
		longCmd,
		"❯ 1. Yes",
		"2. Yes, allow during this session",
		"3. No, tell Claude what to do",
	}, "\n")
	gotMenu := CleanScreenSnippet(menu, 5, 300)
	if len(gotMenu) > 300 {
		t.Fatalf("len(gotMenu) = %d > 300", len(gotMenu))
	}
	if !utf8.ValidString(gotMenu) {
		t.Fatalf("gotMenu is invalid UTF-8")
	}
	for _, want := range []string{"Bash: curl", "1. Yes", "2. Yes, allow during this session", "3. No, tell Claude what to do"} {
		if !strings.Contains(gotMenu, want) {
			t.Errorf("gotMenu missing %q:\n%s", want, gotMenu)
		}
	}
}

func TestStripANSI(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"plain_text", "hello world", "hello world"},
		{"ecma48_csi_params_and_intermediates", "\x1b[38;5;208mhi\x1b[1;2 q\x1b[0m", "hi"},
		{"malformed_csi_stops_before_control_and_non_ascii", "\x1b[1\nhello\x1b[\x00world\x1b[1·ok", "\nhello\x00world·ok"},
		{"truncated_csi_at_eof", "ok\x1b[31", "ok"},
		{"short_esc_2byte_and_3byte_charset", "\x1bM\x1b=\x1b(Bhello\x1b)0\x1b7world\x1b8", "helloworld"},
		{"short_esc_followed_by_control", "\x1b\nline\x1b(\nnext", "\nline\nnext"},
		{"lone_trailing_esc", "hello\x1b", "hello"},
		{"double_esc_before_csi", "\x1b\x1b[31mred\x1b[0m\x1b\x1b", "red"},
		{"c1_csi_and_c1_osc", "\xc2\x9b31mred\xc2\x9b0m\xc2\x9d0;title\xc2\x9c!\xc2\x9d2;t2\x07?\xc2\x9d2;t3\x1b\\.", "red!?."},
		{"osc_bel_st_and_c1_st", "\x1b]0;bel\x07A\x1b]0;st\x1b\\B\x1b]0;c1st\xc2\x9cC", "ABC"},
		{"dcs_sos_pm_apc_terminators", "\x1bPdcs\x1b\\A\x1bXsos\x07B\x1b^pm\xc2\x9cC\x1b_apc\x1b\\D", "ABCD"},
		{"unterminated_string_at_eof", "keep\x1b]0;unterminated", "keep"},
		{"non_c1_0xc2_utf8_preserved", "a·b\u00a0c©d", "a·b\u00a0c©d"},
		{"lone_trailing_0xc2", "ok\xc2", "ok\xc2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripANSI(tc.in); got != tc.want {
				t.Errorf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
