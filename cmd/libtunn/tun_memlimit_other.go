//go:build !ios

package main

import "io"

func applyTUNMemoryLimit(io.Writer) {}
