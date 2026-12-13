// Package web holds the embedded frontend.
package web

import "embed"

//go:embed static
var Files embed.FS
