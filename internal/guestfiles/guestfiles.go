// Package guestfiles holds support files mounted into every sandbox at
// /opt/hermitator/lib alongside the guest binary.
//
// pi-coralbricks-provider is Coral Bricks' own pi extension (MIT), copied
// at the commit its SOURCE names by deploy/vendor-pi-coralbricks.sh. pi
// has no built-in Coral Bricks provider, and the extension keeps up with
// the gateway: its live model list and prices, and an API surface that
// passes images in tool results as images.
package guestfiles

import "embed"

// FS contains the files.
//
//go:embed *.mjs *.py pi-coralbricks-provider
var FS embed.FS
