// Package joincommand renders portable shell instructions without requiring
// the federation runtime or daemon dependencies.
package joincommand

import (
	"encoding/base64"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shellquote"
)

// WithCertificate keeps the selected hub's public PEM bundle on one shell
// line, including when the spoke has no catalog entry for the hub.
func WithCertificate(command, certificate string) string {
	if command == "" || certificate == "" {
		return command
	}
	return command + " --hub-certificate-base64 " + base64.StdEncoding.EncodeToString([]byte(certificate))
}

// Build returns a shell command for joining the supplied grant, or an empty
// string when the instructions lack the authority or target needed for a join.
// signingTemplate adds placeholders for a required signing source.
func Build(in api.FederationJoinInstructions, signingTemplate bool) string {
	caps, err := db.CanonicalFederationCapabilities(in.Capabilities)
	if err != nil || !slices.Contains(strings.Split(caps, ","), "pull") ||
		in.HubURL == "" || in.ProjectName == "" || in.HubProjectID <= 0 ||
		in.Token == "" || in.Actor == "" ||
		(in.PushEnabled && !slices.Contains(strings.Split(caps, ","), "push")) ||
		(in.AdoptExisting && !in.PushEnabled) {
		return ""
	}
	// Join fetches current metadata with the enrollment token, even if the hub
	// has purged history since these instructions were issued.
	args := []string{
		"kata", "federation", "join", "--project", in.ProjectName, "--hub-url", in.HubURL,
		"--hub-project-id", strconv.FormatInt(in.HubProjectID, 10), "--token", in.Token,
		"--capabilities", strings.ReplaceAll(caps, "claim", "lease"), "--actor", in.Actor,
	}
	if in.PushEnabled {
		args = append(args, "--push")
	}
	if in.AllowInsecure {
		args = append(args, "--allow-insecure")
	}
	if in.AdoptExisting {
		args = append(args, "--adopt-existing")
	}
	if signingTemplate {
		args = append(args, "--signing-key-id", "<signing-key-id>", "--signing-key-file", "<absolute-path-to-spoke-key>")
	}
	for i, arg := range args {
		args[i] = shellquote.Quote(arg)
	}
	return strings.Join(args, " ")
}
