package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/uid"
)

// Both HTTP transports must quarantine a denied definition/observation and
// deliver the same retained source after the owner grants its hop actor access.
func TestCronAccessQuarantineRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, transport := range []string{"legacy", "relay"} {
			t.Run(backend+"/"+transport, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				personal := federationtest.NewRelayMatrixNode(t, backend, "runtime")
				if transport == "relay" {
					federationtest.EnrollRelayMatrixReplica(t, root, personal, "spoke-project", true)
				} else {
					project, err := personal.Store.CreateProjectWithUID(ctx, "spoke-project", root.Project.UID)
					require.NoError(t, err)
					personal.Project = project
					_, err = personal.Store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, HubProjectUID: root.Project.UID, ReplayHorizonEventID: 1, Enabled: true, PushEnabled: true, Actor: personal.Account})
					require.NoError(t, err)
					grant, err := root.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ProjectID: &root.Project.ID, SpokeInstanceUID: personal.Store.InstanceUID(), Actor: personal.Account, Capabilities: "pull,push"})
					require.NoError(t, err)
					personal.Credential = config.FederationCredential{HubURL: root.HTTP.URL, HubProjectID: root.Project.ID, Token: grant.Token, Actor: grant.Enrollment.Actor, Capabilities: "pull,push"}
				}
				// Complete initial synchronization before creating the denied data.
				federationtest.SyncRelayMatrixNode(t, personal)
				policy, err := root.Store.CronAccessPolicy(ctx, root.Project.UID)
				require.NoError(t, err)
				policy.Define = db.CronGrant{Mode: "teams"}
				policy.Observe = db.CronGrant{Mode: "teams"}
				policy, _, err = root.Store.SetCronAccessPolicy(ctx, policy, "owner")
				require.NoError(t, err)
				workflow, _, err := personal.Store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: personal.Project.ID, Name: "Example workflow", Actor: personal.Account, Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
				require.NoError(t, err)
				team, _, err := root.Store.CreateTeam(ctx, "runtimes", "owner")
				require.NoError(t, err)
				_, err = root.Store.SetTeamMembership(ctx, team.UID, personal.Credential.Actor, true, "owner")
				require.NoError(t, err)
				retry := func(grant string) {
					t.Helper()
					binding, err := personal.Store.FederationBindingByProject(ctx, personal.Project.ID)
					require.NoError(t, err)
					require.ErrorContains(t, federation.SyncFederationOnce(ctx, personal.Store, binding, personal.Credential), "cron_permission_denied")
					quarantines, err := personal.Store.ActiveFederationQuarantinesByProject(ctx, personal.Project.ID)
					require.NoError(t, err)
					require.Len(t, quarantines, 1)
					q := quarantines[0]
					require.Equal(t, db.FederationQuarantineDirectionPush, q.Direction)
					require.Contains(t, q.Error, "cron_permission_denied")
					if grant == "define" {
						policy.Define = db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}}
					} else {
						policy.Observe = db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}}
					}
					policy, _, err = root.Store.SetCronAccessPolicy(ctx, policy, "owner")
					require.NoError(t, err)
					_, err = personal.Store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{ID: q.ID, ProjectID: personal.Project.ID, Actor: "owner", Reason: "hop actor now has the required cron grant"})
					require.NoError(t, err)
					federationtest.SyncRelayMatrixNode(t, personal)
					remaining, err := personal.Store.ActiveFederationQuarantinesByProject(ctx, personal.Project.ID)
					require.NoError(t, err)
					require.Empty(t, remaining)
				}
				retry("define")
				mirrored, err := root.Store.CronWorkflow(ctx, root.Project.ID, workflow.UID)
				require.NoError(t, err)
				require.Equal(t, workflow.DefinitionEventUID, mirrored.DefinitionEventUID)
				runUID, err := uid.New()
				require.NoError(t, err)
				observed, err := personal.Store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: personal.Project.ID, UID: runUID, WorkflowUID: &workflow.UID, WorkflowDefinitionEventUID: &workflow.DefinitionEventUID, Actor: personal.Account, Status: "running", Summary: cron.Summary{Version: 1}})
				require.NoError(t, err)
				retry("observe")
				run, err := root.Store.CronRun(ctx, root.Project.ID, runUID)
				require.NoError(t, err)
				require.Equal(t, observed.Run.Actor, run.Actor)
				require.Equal(t, observed.Run.UID, run.UID)
				require.Equal(t, observed.Run.Revision, run.Revision)
				require.Equal(t, observed.Run.WorkflowDefinitionEventUID, run.WorkflowDefinitionEventUID)
			})
		}
	}
}
