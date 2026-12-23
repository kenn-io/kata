package daemonruntime

const (
	// WebOriginHeader advertises the canonical browser origin on session errors.
	WebOriginHeader = "X-Kata-Web-Origin"
	// WebAuthenticationHeader advertises how the canonical browser origin authenticates.
	WebAuthenticationHeader = "X-Kata-Web-Authentication"
	// RequestTimeoutHeader carries a non-streaming client's remaining request
	// budget in milliseconds so the daemon can answer or log a diagnostic when
	// the client is about to give up.
	RequestTimeoutHeader = "X-Kata-Request-Timeout-Ms"
)
