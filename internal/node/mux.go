package node

import (
	"os/exec"
)

// muxSpec is the agent's terminal mux and its create-or-attach command.
type muxSpec struct {
	Name string // herdr | tmux | shell
	Path string
}

// detectMux picks the agent's terminal mux: herdr → tmux → login shell.
// override forces one ("herdr", "tmux", "shell").
func detectMux(override string) muxSpec {
	try := []string{"herdr", "tmux"}
	switch override {
	case "shell":
		return muxSpec{Name: "shell"}
	case "herdr", "tmux":
		try = []string{override}
	}
	for _, name := range try {
		if p, err := exec.LookPath(name); err == nil {
			return muxSpec{Name: name, Path: p}
		}
	}
	return muxSpec{Name: "shell"}
}

// sessionName is the create-or-attach session the agent uses. herdr's default
// session is literally named "default"; tmux has no default session name
// (an unnamed session becomes "0"), so we name ours "default" for parity on a
// dedicated socket, never touching the user's own tmux server.
const sessionName = "default"

// command is the only thing the agent's embedded SSH server will run.
func (m muxSpec) command() *exec.Cmd {
	switch m.Name {
	case "herdr":
		return exec.Command(m.Path, "--session", sessionName)
	case "tmux":
		return exec.Command(m.Path, "-L", "tunn", "new-session", "-A", "-s", sessionName)
	}
	return loginShell()
}
