package gitlabsync

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"go.kenn.io/kata/internal/config"
)

// AllowedHostsEnv lists exact self-managed GitLab hosts the daemon may contact.
const AllowedHostsEnv = "KATA_GITLAB_SYNC_ALLOWED_HOSTS"

// IsTrustedHost reports whether host is gitlab.com or explicitly allow-listed.
// The allow-list gates remote inference, API requests, and credential egress.
func IsTrustedHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if !config.ValidGitLabHost(host) {
		return false
	}
	if host == defaultHost {
		return true
	}
	for allowed := range strings.SplitSeq(os.Getenv(AllowedHostsEnv), ",") {
		if host == strings.ToLower(strings.TrimSpace(allowed)) {
			return true
		}
	}
	return false
}

// ParseRemote extracts a trusted GitLab host and nested project path from a
// git remote URL, SCP-style remote, or normalized host/path alias.
func ParseRemote(remote string) (Binding, error) {
	remote = strings.TrimSpace(remote)
	var host, path string
	switch {
	case remote == "":
		return Binding{}, fmt.Errorf("parse GitLab remote: empty remote")
	case strings.Contains(remote, "://"):
		u, err := url.Parse(remote)
		if err != nil || u.Host == "" {
			return Binding{}, fmt.Errorf("parse GitLab remote: invalid URL")
		}
		switch u.Scheme {
		case "https":
			if u.Port() != "" {
				host = strings.ToLower(u.Host)
			} else {
				host = strings.ToLower(u.Hostname())
			}
		case "ssh":
			// SSH ports differ from the HTTPS API port, so keep the host only.
			if u.User != nil && u.User.Username() != "git" {
				return Binding{}, fmt.Errorf("parse GitLab remote: unsupported ssh user")
			}
			host = strings.ToLower(u.Hostname())
		default:
			return Binding{}, fmt.Errorf("parse GitLab remote: unsupported scheme %q", u.Scheme)
		}
		unescaped, err := url.PathUnescape(u.EscapedPath())
		if err != nil {
			return Binding{}, fmt.Errorf("parse GitLab remote: invalid path escaping")
		}
		path = unescaped
	case strings.HasPrefix(remote, "git@"):
		var ok bool
		host, path, ok = strings.Cut(strings.TrimPrefix(remote, "git@"), ":")
		if !ok {
			return Binding{}, fmt.Errorf("parse GitLab remote: missing project path")
		}
	default:
		host, path, _ = strings.Cut(remote, "/")
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if !IsTrustedHost(host) {
		return Binding{}, fmt.Errorf("parse GitLab remote: untrusted host %q", host)
	}
	path, err := NormalizeProjectPath(path)
	if err != nil {
		return Binding{}, err
	}
	return Binding{Host: host, ProjectPath: path}, nil
}

func normalizeBinding(b Binding) (Binding, error) {
	b.Host = strings.ToLower(strings.TrimSpace(b.Host))
	if !IsTrustedHost(b.Host) {
		return Binding{}, fmt.Errorf("GitLab host %q is not trusted; add it to %s", b.Host, AllowedHostsEnv)
	}
	if b.ProjectID < 0 {
		return Binding{}, fmt.Errorf("GitLab project ID must be positive")
	}
	if b.ProjectPath != "" || b.ProjectID == 0 {
		path, err := NormalizeProjectPath(b.ProjectPath)
		if err != nil {
			return Binding{}, err
		}
		b.ProjectPath = path
	}
	return b, nil
}
