package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// whoamiIdentity is the actor kata whoami reports. ClientActor and
// ClientSource are set only when a daemon-assigned actor replaces a
// different client-resolved one.
type whoamiIdentity struct {
	Actor        string `json:"actor"`
	Source       string `json:"source"`
	Auth         string `json:"auth,omitempty"`
	ClientActor  string `json:"client_actor,omitempty"`
	ClientSource string `json:"client_source,omitempty"`
}

func newWhoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "show resolved actor and source",
		Long: `Print the actor writes will carry and where it came from (--as, KATA_AUTHOR,
USER, or git). When the selected daemon authenticates with a token that
carries an actor, that actor wins: whoami reports source=daemon and the auth
kind, plus client_actor and client_source when the client-side actor differs.
Without a reachable daemon or a token actor it prints the client-resolved
actor. It never starts a daemon.`,
		Example: `  kata whoami --agent`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			actor, source := resolveActor(ctx, flags.As, nil)
			id := whoamiIdentity{Actor: actor, Source: source}
			if daemonActor, authKind, ok := daemonIdentity(ctx); ok {
				id = whoamiIdentity{Actor: daemonActor, Source: "daemon", Auth: authKind}
				if daemonActor != actor {
					id.ClientActor, id.ClientSource = actor, source
				}
			}
			mode := currentOutputMode()
			if mode == outputAgent {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "OK whoami%s\n", whoamiFields(id, agentValue, " "))
				return err
			}
			if mode == outputJSON {
				var buf bytes.Buffer
				if err := emitJSON(&buf, id); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n",
				strings.TrimPrefix(whoamiFields(id, func(s string) string { return s }, " "), " "))
			return err
		},
	}
}

func whoamiFields(id whoamiIdentity, format func(string) string, sep string) string {
	var b strings.Builder
	for _, f := range [][2]string{
		{"actor", id.Actor}, {"source", id.Source}, {"auth", id.Auth},
		{"client_actor", id.ClientActor}, {"client_source", id.ClientSource},
	} {
		if f[1] != "" {
			b.WriteString(sep + f[0] + "=" + format(f[1]))
		}
	}
	return b.String()
}

// daemonIdentity returns the actor the selected daemon attributes writes to,
// like kata status does. ok is false when no daemon is reachable or its
// credential carries no actor, so whoami keeps working offline.
func daemonIdentity(ctx context.Context) (actor, authKind string, ok bool) {
	resolved, err := discoverDaemonResolved(ctx)
	if err != nil {
		return "", "", false
	}
	hc, err := httpClientForResolved(ctx, resolved)
	if err != nil {
		return "", "", false
	}
	var instance instanceStatusForCLI
	if err := getInstanceStatus(ctx, hc, resolved.BaseURL, &instance); err != nil || instance.Auth.Actor == "" {
		return "", "", false
	}
	return instance.Auth.Actor, instance.Auth.Kind, true
}
