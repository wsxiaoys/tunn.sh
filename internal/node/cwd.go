package node

import "tunn.sh/internal/muxer"

// term is what a cwd reader may look at: the PTY a web terminal runs on, the
// process the node started there (a shell, or a muxer it runs), and the
// --shell command that started it ("" for the login shell).
type term struct {
	ptmx  ptyHandle
	pid   int
	shell string
	// unit is the unit a client picked (a pane id) for a herdr session: the
	// state marks THAT unit active instead of herdr's own focused pane, so the
	// app's tab strip — and the Chat view that follows it — move with the pick.
	// "" means no pick yet, and herdr's own focused pane leads.
	unit string
}

// muxQuery builds a muxer.Query from this terminal snapshot.
func (t term) muxQuery(needCwd bool) muxer.Query {
	return muxer.Query{Shell: t.shell, PID: t.pid, Unit: t.unit, NeedCwd: needCwd}
}
