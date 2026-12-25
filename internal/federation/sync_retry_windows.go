//go:build windows

package federation

import "golang.org/x/sys/windows"

const (
	connRefused = windows.WSAECONNREFUSED
	connReset   = windows.WSAECONNRESET
)
