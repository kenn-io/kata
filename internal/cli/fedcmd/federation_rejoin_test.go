package fedcmd

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
)

func TestFederationRevokeAllCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	dbPath := filepath.Join(home, "kata.db")
	t.Setenv("KATA_DSN", dbPath)

	store, err := sqlitestore.Open(t.Context(), dbPath)
	require.NoError(t, err)
	proj, err := store.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: proj.ID, Role: db.FederationRoleHub, HubProjectID: proj.ID, HubProjectUID: proj.UID, Enabled: true,
	})
	require.NoError(t, err)
	grant, err := store.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: store.InstanceUID(), ProjectID: &proj.ID, Capabilities: "pull,push", Actor: "member",
	})
	require.NoError(t, err)
	require.NoError(t, store.Close())

	out, err := realdaemon.RunCmdOutput(t, nil, "federation", "revoke-all", "--target", dbPath)
	require.NoError(t, err)
	require.Contains(t, out, "revoked 1 active federation enrollment(s)")

	reopened, err := sqlitestore.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	_, authErr := reopened.AuthorizeFederationToken(t.Context(), grant.Token, proj.ID, "pull")
	require.ErrorIs(t, authErr, db.ErrNotFound)
}

func TestFederationRejoinCLIConfirmCancelAndNonInteractive(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	spokePath := filepath.Join(home, "spoke.db")
	t.Setenv("KATA_DSN", spokePath)

	root := federationtest.NewRecoveryRoot(t, "sqlite")
	kept, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
		ProjectID: root.Project.ID, Title: "Kept on hub", Author: root.Account,
	})
	require.NoError(t, err)

	spokeStore, err := sqlitestore.Open(ctx, spokePath)
	require.NoError(t, err)
	spokeProj, err := spokeStore.CreateProjectWithUID(ctx, "spoke-project", root.Project.UID)
	require.NoError(t, err)
	hubBinding, err := root.Store.FederationBindingByProject(ctx, root.Project.ID)
	require.NoError(t, err)
	_, err = spokeStore.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeProj.ID, Role: db.FederationRoleSpoke, HubURL: root.HTTP.URL,
		HubProjectID: root.Project.ID, HubProjectUID: root.Project.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID, Actor: root.Account,
		Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	localPending, _, err := spokeStore.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProj.ID, Title: "Local unaccepted", Author: "local-member",
	})
	require.NoError(t, err)
	spokeUID := spokeStore.InstanceUID()
	require.NoError(t, spokeStore.Close())

	freshGrant, err := root.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeUID, ProjectID: &root.Project.ID, Capabilities: "pull,push", Actor: root.Account,
	})
	require.NoError(t, err)

	baseArgs := []string{
		"rejoin", "--target", spokePath,
		"--hub-url", root.HTTP.URL, "--hub-project-id", strconv.FormatInt(root.Project.ID, 10),
		"--token", freshGrant.Token, "--actor", root.Account, "--push",
	}
	cli.Flags.Project = "spoke-project"
	t.Cleanup(func() { cli.Flags.Project = "" })

	// Non-interactive stdin (EOF) without --yes prints preview/warnings and refuses without mutating.
	var stdout, stderr bytes.Buffer
	cmd := NewFederationCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(baseArgs)
	_ = clitest.RequireCLIError(t, cmd.ExecuteContext(ctx), cli.ExitValidation)
	errText := stderr.String()
	require.Contains(t, errText, "Changes we know of for spoke-project (incomplete")
	require.Contains(t, errText, "this list is incomplete")
	require.Contains(t, errText, "changes made after the restored backup may be missing on the server")
	require.Contains(t, errText, "signing keys and passwords/tokens are not included")

	// Declining confirmation cancels cleanly without replacing the local issue.
	stdout.Reset()
	stderr.Reset()
	cmd = NewFederationCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetArgs(baseArgs)
	_ = clitest.RequireCLIError(t, cmd.ExecuteContext(ctx), cli.ExitValidation)

	// Confirming with "y" backs up and rejoins cleanly.
	backupFile := filepath.Join(home, "custom-backup.jsonl")
	stdout.Reset()
	stderr.Reset()
	cmd = NewFederationCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetArgs(append(append([]string(nil), baseArgs...), "--backup", backupFile))
	require.NoError(t, cmd.ExecuteContext(ctx))
	require.Contains(t, stdout.String(), "rejoined spoke-project (verified backup: "+backupFile+")")

	reopened, err := sqlitestore.Open(ctx, spokePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	_, err = reopened.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = reopened.IssueByUID(ctx, localPending.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)

	// --yes succeeds non-interactively without stdin.
	stdout.Reset()
	stderr.Reset()
	cmd = NewFederationCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(append(append([]string(nil), baseArgs...), "--yes"))
	require.NoError(t, cmd.ExecuteContext(ctx))

	// Stored credential updated and backup is valid.
	cred, ok, err := config.DefaultFederationCredentialStore().FederationCredential(ctx, root.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, freshGrant.Token, cred.Token)
	f, err := os.Open(backupFile) //nolint:gosec // test temp backup path
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.NoError(t, jsonl.ValidateBackup(ctx, f, spokeUID))
}

func TestFederationBridgeStatusShowsRevokedHint(t *testing.T) {
	server := newFederationRebindCLIServer(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/federation/bridges/shared-replica", r.URL.Path)
		writeFederationRebindJSON(t, w, map[string]any{
			"project_name": "shared-replica", "project_uid": "00000000000000000000000003",
			"hub_catalog": "example-hub", "hub_url": "https://hub.example",
			"upstream_account": "member", "local_account": "local-member",
			"direction": "bidirectional", "state": "revoked", "credential_status": "revoked",
		})
	})
	human, err := runFederationRebindAgainstServer(t, server.URL, "--project", "shared-replica", "federation", "bridge", "status")
	require.NoError(t, err)
	require.Contains(t, human, "hint: "+httpd.FederationAccessWithdrawnHint)
}
