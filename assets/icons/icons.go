// Package icons exposes the shared browser favicon to the standalone MCP listener.
package icons

import _ "embed"

// Favicon is the generated multi-resolution ICO image.
//
//go:embed favicon.ico
var Favicon []byte
