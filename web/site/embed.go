// Package site is the tunn.sh landing page (PLAN-M6): one static HTML file,
// embedded here because go:embed cannot reach outside its package directory.
// internal/web serves it at https://tunn.sh.
package site

import _ "embed"

// HTML is index.html: plain HTML with one inline stylesheet and no scripts.
//
//go:embed index.html
var HTML []byte
