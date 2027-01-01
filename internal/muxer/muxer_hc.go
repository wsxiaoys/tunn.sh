package muxer

import (
	"context"
	"errors"
	"strings"
)

// hcMuxer drives herdr-core (hc), herdr's headless runtime. Unlike the TUI
// muxers, hc has a flat machine × terminal model: no tabs, panes, or shared
// focus. Following Herdr.app's opt-in space model, only live local terminals
// carrying a valid labels["herdr.space"] (with read-only "herdr-app" document
// lookup for space names and ordering) or explicit labels["workspace"] are
// exposed as tabs; unlabeled background workers remain hidden. All terminal
// inspection, lifecycle mutations, and live streams flow over hc's local framed
// JSON-RPC 2.0 Unix socket (hcHub and hcStream), and agent status comes from
// OSC 7501 only, never guessed from screen text.
type hcMuxer struct{}

func (hcMuxer) Name() string { return "hc" }

// AttachCmd returns the attach form offered in the install picker. The node
// intercepts it via protoSource and opens an in-process framed stream instead
// of exec'ing the hc CLI.
func (hcMuxer) AttachCmd() string { return "hc attach" }

// ensureAttachUnit implements attachUnitEnsurer: ensures a local hc core is
// running (starting it once via `hc server start` when no socket exists and
// HC_SOCKET is unset) and has at least one live terminal before interactive
// proto attach. Always returns "" because hc attaches in-process.
func (hcMuxer) ensureAttachUnit(ctx context.Context, q Query) (string, error) {
	_ = hcWithSocket(ctx, true, func(sock string) error {
		return hcHubFor(sock).EnsureAttachUnit(ctx, q)
	})
	return "", nil
}

// StripEnv drops hc's nesting markers (HC_TERMINAL_ID, HC_SCOPE, etc.) so a
// child terminal started by a daemon running inside hc does not inherit the
// parent terminal's identity.
func (hcMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "HC_")
}

func (hcMuxer) ChildEnv() []string { return nil }

// Tabs lists hc's visible live local terminals (those carrying a valid
// labels["herdr.space"] or labels["workspace"] label) via the persistent framed
// hcHub, populating Workspace and WorkspaceLabel and hiding unlabeled
// background workers. Because hc has no shared focus, Active simply follows the
// session's remembered pick (q.Unit).
func (hcMuxer) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	var (
		tabs []Tab
		cwd  string
	)
	err := hcWithSocket(ctx, false, func(sock string) error {
		var err error
		tabs, cwd, err = hcHubFor(sock).Tabs(ctx, q)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return tabs, cwd, nil
}

// source implements protoSource: opens an in-process framed terminal stream
// for unit id (or q.Unit, $HC_TERMINAL_ID, or the first live terminal) over
// hc's local Unix socket.
func (hcMuxer) Source(ctx context.Context, q Query, id string) (ProtoStream, error) {
	var stream *hcStream
	err := hcWithSocket(ctx, false, func(sock string) error {
		hub := hcHubFor(sock)
		want := firstNonEmpty(id, q.Unit, envLookup("HC_TERMINAL_ID"))
		usedDefault := false
		if want == "" {
			var err error
			want, err = hub.DefaultAttachID(ctx)
			if err != nil {
				return err
			}
			if want == "" {
				return errors.New("hc: no live terminals to attach")
			}
			usedDefault = true
		}
		openFor := func(target string) (*hcStream, error) {
			cols, rows, cellW, cellH := q.Cols, q.Rows, q.CellW, q.CellH
			if q.KeepSize {
				if c, r := hub.TerminalSize(ctx, target); c > 0 && r > 0 {
					cols, rows = c, r
				}
				cellW, cellH = 0, 0
			}
			return openHCStreamWithKeepSize(ctx, sock, target, cols, rows, cellW, cellH, q.KeepSize)
		}
		s, err := openFor(want)
		if err != nil && usedDefault {
			fallback, ferr := hub.FirstLiveID(ctx)
			if ferr == nil && fallback != "" && fallback != want {
				want = fallback
				s, err = openFor(want)
			}
		}
		if err != nil {
			return err
		}
		hub.NoteActive(want)
		stream = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// SelectTab is the identity: hc has no shared focus verb, so the session
// remembers the client's picked terminal address and retargets any active
// protoSource stream to it.
func (hcMuxer) SelectTab(ctx context.Context, _ Query, id string) (string, error) {
	if id != "" {
		_ = hcWithSocket(ctx, false, func(sock string) error {
			hcHubFor(sock).NoteActive(id)
			return nil
		})
	}
	return id, nil
}

// NewTab starts a new terminal via hcHub (`terminal.run` RPC), assigning
// keep=true and labels["herdr.space"] + labels["herdr.tab"] for Herdr.app
// spaces and default/empty/"main" targets (minting a fresh space ID when none
// exist yet), or forwarding a custom non-Herdr.app opts.Workspace as
// labels["workspace"], and starting the local core once via `hc server start`
// when no socket exists and HC_SOCKET is unset. Returns the created terminal's
// address.
func (hcMuxer) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	if _, err := harnessCommand(opts.Harness, opts.Prompt); err != nil {
		return q.Unit, err
	}
	next := q.Unit
	err := hcWithSocket(ctx, true, func(sock string) error {
		id, err := hcHubFor(sock).NewTab(ctx, q, opts)
		if err != nil {
			return err
		}
		next = id
		return nil
	})
	if err != nil {
		return q.Unit, err
	}
	return next, nil
}

// CloseTab ends the terminal's program via hcHub (`terminal.kill` RPC).
// Closing a non-active terminal preserves q.Unit; closing the active terminal
// returns the surviving neighbour address (or "" when none remain) so
// session.tabAction retargets runProto instead of dropping the SSH session.
func (hcMuxer) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	next := q.Unit
	err := hcWithSocket(ctx, false, func(sock string) error {
		var err error
		next, err = hcHubFor(sock).CloseTab(ctx, q, id)
		return err
	})
	if err != nil {
		return q.Unit, err
	}
	return next, nil
}

// fallbackUnit implements unitFallbacker: picks a surviving hc terminal via
// hcHub when the attached terminal exits so runProto stays alive while other
// tabs remain.
func (hcMuxer) FallbackUnit(ctx context.Context, q Query, closedUnit string) string {
	var next string
	if err := hcWithSocket(ctx, false, func(sock string) error {
		var err error
		next, err = hcHubFor(sock).fallbackUnit(ctx, q, closedUnit)
		return err
	}); err != nil {
		return ""
	}
	return next
}

// CaptureScreen implements ScreenCapturer via hcHub's persistent OpenRPC
// connection (`terminal.read` with `lines: 0`).
func (hcMuxer) CaptureScreen(ctx context.Context, _ Query, id string) (string, error) {
	var text string
	err := hcWithSocket(ctx, false, func(sock string) error {
		var err error
		text, err = hcHubFor(sock).ReadScreen(ctx, id)
		return err
	})
	if err != nil {
		return "", err
	}
	return text, nil
}

// SendInput implements InputSender via hcHub's persistent OpenRPC connection
// (`terminal.interrupt`, `terminal.send`, `terminal.keys`).
func (hcMuxer) SendInput(ctx context.Context, _ Query, id string, req InputRequest) error {
	if err := ValidateInputRequest(req); err != nil {
		return err
	}
	return hcWithSocket(ctx, false, func(sock string) error {
		return hcHubFor(sock).SendInput(ctx, id, req)
	})
}
