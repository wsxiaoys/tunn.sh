// Package tnet provides an embeddable tunn.sh client facade backed by a
// per-client scoped relay SSH pool and node dial pool.
//
// Each Client owns its own relayssh.RelayPool and exitdial.NodePool rather
// than sharing process-wide state, and stays silent by default (diagnostics
// route exclusively through Config.Logf).
package tnet
