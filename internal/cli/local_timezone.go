package cli

import (
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
)

// LocaltimePath is the system zone link; tests override it.
var LocaltimePath = recurrenceclient.DefaultLocaltimePath

// LocalTimeZoneName names the CLI's local IANA zone: TZ first, then the
// /etc/localtime link. It returns "" when nothing names a zone, so the daemon
// falls back to its own timezone.
func LocalTimeZoneName() string {
	return recurrenceclient.LocalZone(LocaltimePath)
}
