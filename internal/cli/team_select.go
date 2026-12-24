package cli

import (
	"context"
	"fmt"
	"strings"

	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// ListTeamsForResolution lists the teams on the daemon.
func ListTeamsForResolution(ctx context.Context, client *kataclient.Client) ([]generated.Team, error) {
	wire, callErr := client.ListTeamsWithResponse(ctx)
	if wire == nil {
		return nil, ExternalCLITransportError(wire, callErr)
	}
	if err := ExternalCLIResponseError(wire.StatusCode, wire.Body, callErr); err != nil {
		return nil, err
	}
	if wire.JSON200 == nil {
		return nil, fmt.Errorf("daemon returned no team list")
	}
	return wire.JSON200.Teams, nil
}

// MatchTeamUID returns the UID of the team that selector names.
func MatchTeamUID(teams []generated.Team, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	resolved := ""
	for _, team := range teams {
		if team.Name == selector || team.UID == selector {
			if resolved != "" && resolved != team.UID {
				return "", &Error{Message: "team selector is ambiguous; use its UID", Kind: KindConflict, ExitCode: ExitConflict}
			}
			resolved = team.UID
		}
	}
	if resolved == "" {
		return "", &Error{Message: "team not found", Kind: KindNotFound, ExitCode: ExitNotFound}
	}
	return resolved, nil
}

// ResolveInitialTeamUIDs returns the UIDs of the named teams.
func ResolveInitialTeamUIDs(ctx context.Context, client *kataclient.Client, names []string) ([]string, error) {
	teams := make([]string, 0, len(names))
	if len(names) == 0 {
		return teams, nil
	}
	listed, err := ListTeamsForResolution(ctx, client)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		uid, err := MatchTeamUID(listed, name)
		if err != nil {
			return nil, err
		}
		teams = append(teams, uid)
	}
	return teams, nil
}
