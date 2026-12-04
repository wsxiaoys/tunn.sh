package node

import "os"

// herdrSocketEnv returns the environment a herdr child needs from us: the
// daemon's own HERDR_SOCKET_PATH, re-exported (buildEnv drops every HERDR_* as
// a nesting marker, so a herdr session spawned by a daemon that itself runs
// inside a herdr pane would otherwise lose the server its session belongs to).
//
// Nothing else: a herdr session gets no config file of its own. The per-client
// profile that used to live here (its own onboarding and, to keep explicit
// hyperlinks tappable in the app, ui.mouse_capture = false) is gone, so the TUI
// runs on the node user's own ~/.config/herdr/config.toml — mouse capture
// included, which is what the TUI's own controls (clicking tabs, dragging split
// borders) need. The profile only ever existed to override that user's config.
func herdrSocketEnv() []string {
	if s := os.Getenv("HERDR_SOCKET_PATH"); s != "" {
		return []string{"HERDR_SOCKET_PATH=" + s}
	}
	return nil
}
