//go:build windows

package main

import (
	"io"

	"tunn.sh/internal/x/link/listener"
)

type resumeGraceSignal struct{}

func newResumeGraceSignal(_ io.Writer) *resumeGraceSignal { return &resumeGraceSignal{} }

func (*resumeGraceSignal) attach(*listener.Listener) {}

func (*resumeGraceSignal) Stop() {}
