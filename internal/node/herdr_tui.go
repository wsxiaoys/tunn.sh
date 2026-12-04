package node

import (
	"os"
	"path/filepath"

	"tunn.sh/internal/env"
)

// A herdr session runs the herdr TUI (the bare `herdr` invocation), and the
// node hands that client a config file of its own through HERDR_CONFIG_PATH.
// herdr reads `ui.mouse_capture` from the CLIENT's config, and with capture on
// its TUI withholds explicit hyperlinks from the outer terminal — so a link an
// agent prints inside a pane reaches the app as plain text and cannot be
// tapped. With capture off the TUI passes them through, which is what the app
// needs; and `onboarding` settles herdr's first-run setup card, which shows
// whenever the key is missing — i.e. on every client this node spawns, right on
// top of the pane the person opened the session for. A per-client config keeps
// both settings on OUR client without touching the user's own
// ~/.config/herdr/config.toml, which keeps its own choice (see `herdr pane`/unit
// state in muxer.go for the rest of the integration).
const herdrTUIProfile = "onboarding = false\n\n[ui]\nmouse_capture = false\n"

// herdrTUIProfilePath is where that config lives: the durable state dir, not
// the regenerable cache, so a node upgrade does not rewrite it mid-session.
func herdrTUIProfilePath() string {
	return filepath.Join(env.StateDir(), "herdr-tui.toml")
}

// herdrTUIEnv returns the environment a herdr TUI child needs: the profile
// above, plus the daemon's own HERDR_SOCKET_PATH re-exported (buildEnv drops
// every HERDR_* as a nesting marker, so a daemon started inside a herdr pane
// would otherwise lose the server its session belongs to).
//
// A profile that cannot be written is not fatal: the child then runs on the
// user's own config, exactly as it did before this existed.
func herdrTUIEnv() []string {
	out := herdrSocketEnv()
	if out == nil {
		out = []string{}
	}
	p := herdrTUIProfilePath()
	if b, err := os.ReadFile(p); err == nil && string(b) == herdrTUIProfile {
		return append(out, "HERDR_CONFIG_PATH="+p)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return out
	}
	if err := os.WriteFile(p, []byte(herdrTUIProfile), 0o600); err != nil {
		return out
	}
	return append(out, "HERDR_CONFIG_PATH="+p)
}

// herdrSocketEnv re-exports the daemon's HERDR_SOCKET_PATH when it carries one.
func herdrSocketEnv() []string {
	if s := os.Getenv("HERDR_SOCKET_PATH"); s != "" {
		return []string{"HERDR_SOCKET_PATH=" + s}
	}
	return nil
}
