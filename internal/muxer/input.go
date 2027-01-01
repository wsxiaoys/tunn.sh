package muxer

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors returned by input and screen helpers so HTTP callers can map
// them cleanly to 400 / 404 / 501 status codes.
var (
	ErrEmptyInput       = errors.New("muxer: input request is empty")
	ErrInvalidKey       = errors.New("muxer: unsupported key name")
	ErrUnsupportedInput = errors.New("muxer: input sending unsupported")
	ErrTabNotFound      = errors.New("muxer: tab not found")
)

// InputRequest describes programmatic input to send to one muxer tab.
// Execution order when multiple fields are set: Interrupt, Text, Keys, Submit.
type InputRequest struct {
	Text      string   `json:"text,omitempty"`
	Keys      []string `json:"keys,omitempty"`
	Submit    bool     `json:"submit,omitempty"`
	Interrupt bool     `json:"interrupt,omitempty"`
}

// InputSender is an optional capability on a Muxer for delivering programmatic
// text, named keys, submit (Enter), or interrupt (Ctrl-C / stop key) to a tab.
type InputSender interface {
	SendInput(ctx context.Context, q Query, id string, req InputRequest) error
}

type inputKeySpec struct {
	hc   string
	tmux string
	vt   string
}

var supportedInputKeys = map[string]inputKeySpec{
	"enter":     {hc: "enter", tmux: "Enter", vt: "\r"},
	"escape":    {hc: "esc", tmux: "Escape", vt: "\x1b"},
	"up":        {hc: "up", tmux: "Up", vt: "\x1b[A"},
	"down":      {hc: "down", tmux: "Down", vt: "\x1b[B"},
	"left":      {hc: "left", tmux: "Left", vt: "\x1b[D"},
	"right":     {hc: "right", tmux: "Right", vt: "\x1b[C"},
	"tab":       {hc: "tab", tmux: "Tab", vt: "\t"},
	"backspace": {hc: "backspace", tmux: "BSpace", vt: "\x7f"},
	"space":     {hc: "space", tmux: "Space", vt: " "},
	"ctrl-c":    {hc: "ctrl+c", tmux: "C-c", vt: "\x03"},
	"ctrl-d":    {hc: "ctrl+d", tmux: "C-d", vt: "\x04"},
	"ctrl-u":    {hc: "ctrl+u", tmux: "C-u", vt: "\x15"},
	"ctrl-k":    {hc: "ctrl+k", tmux: "C-k", vt: "\x0b"},
}

func lookupInputKey(name string) (inputKeySpec, bool) {
	spec, ok := supportedInputKeys[strings.ToLower(strings.TrimSpace(name))]
	return spec, ok
}

// ValidateInputRequest verifies that req has at least one action and that every
// entry in req.Keys is a supported canonical key name.
func ValidateInputRequest(req InputRequest) error {
	if !req.Interrupt && req.Text == "" && len(req.Keys) == 0 && !req.Submit {
		return ErrEmptyInput
	}
	for _, k := range req.Keys {
		if _, ok := lookupInputKey(k); !ok {
			return fmt.Errorf("%w: %q", ErrInvalidKey, k)
		}
	}
	return nil
}

// SendInput validates req and delivers it to unit id on m if m implements
// InputSender.
func SendInput(ctx context.Context, m Muxer, q Query, id string, req InputRequest) error {
	if err := ValidateInputRequest(req); err != nil {
		return err
	}
	if m == nil {
		return ErrUnsupportedInput
	}
	sender, ok := m.(InputSender)
	if !ok {
		return ErrUnsupportedInput
	}
	return sender.SendInput(ctx, q, id, req)
}
