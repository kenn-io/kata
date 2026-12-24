//go:build !linux

package httpd

import (
	"runtime"
)

func federationPollCPUs() int {
	return runtime.GOMAXPROCS(0)
}
