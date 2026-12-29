package tui

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

func TestFederationEnrollmentKeepsHubCertificate(t *testing.T) {
	spoke := testenv.New(t)
	metadata := federationMetadataBody("hub-project")
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ping":
			respondJSON(t, w, map[string]any{"ok": true, "service": "kata", "version": "example"})
		case "/api/v1/projects/42/federation/enable":
			assert.Equal(t, "Bearer hub-admin", r.Header.Get("Authorization"))
			respondJSON(t, w, metadata)
		case "/api/v1/federation/enrollments":
			assert.Equal(t, "Bearer hub-admin", r.Header.Get("Authorization"))
			respondJSON(t, w, api.FederationEnrollmentOut{ID: 7, ProjectID: &metadata.ProjectID, Token: "project-token", Actor: "example-user", Capabilities: "pull"})
		case "/api/v1/projects/42/federation/metadata":
			assert.Equal(t, "Bearer project-token", r.Header.Get("Authorization"))
			respondJSON(t, w, metadata)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw})
	data := fmt.Appendf(nil, "[[daemon]]\nname='team'\nurl=%q\ncertificate=%q\ntoken='hub-admin'\n", hub.URL, cert)
	require.NoError(t, os.WriteFile(filepath.Join(spoke.Home, "config.toml"), data, 0o600))
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	require.NoError(t, err)
	draft := federationDraft{
		HubTarget: daemonTargetsFromConfig(cfg.Daemons)[0], HubProjectID: metadata.ProjectID,
		HubProjectName: metadata.ProjectName, Operation: federationOperationCreateReplica,
		RequestedActor: "example-user", APICapabilities: "pull",
	}
	_, err = runFederationEnrollment(t.Context(), draft, spoke.DB.InstanceUID(), daemonTarget{Local: true}, tuiclient.NewClient(spoke.URL, spoke.HTTP))
	require.NoError(t, err)
	credentials, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	grant := credentials.Projects[metadata.ProjectUID]
	assert.Equal(t, "project-token", grant.Token)
	assert.Equal(t, string(cert), grant.Certificate)

	// The recovery command must also work if the spoke was unavailable.
	result, err := runFederationEnrollment(t.Context(), draft, spoke.DB.InstanceUID(), daemonTarget{Local: true}, nil)
	require.Error(t, err)
	require.Equal(t, "join", result.Recovery.Stage)
	command := federationRecoveryCommandString(result.Recovery.Command)
	assert.Contains(t, command, "--hub-certificate-base64 "+base64.StdEncoding.EncodeToString(cert))
	assert.NotContains(t, command, "hub-admin")
}
