package server

import _ "embed"

// indexHTML is the embedded single-page console (vanilla JS, no external deps).
//
//go:embed web/index.html
var indexHTML []byte
