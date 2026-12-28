package eventapi

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

func TestBrowserEventStreamRevalidatesSessionAuthority(t *testing.T) {
	t.Run("logout", func(t *testing.T) {
		manager := daemontest.NewUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
		issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/views/inbox")
		require.NoError(t, err)
		ctx := httpd.WithWebSessionRevalidation(t.Context(), manager, issued.Cookie, issued.Session)
		manager.Logout(issued.Session)
		assertStreamRejectsInvalidatedSession(ctx, t)
	})

	t.Run("expiry", func(t *testing.T) {
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
			Origin:     "http://127.0.0.1:28123",
			InstanceID: "instance_b",
			Clock:      func() time.Time { return now },
			Entropy:    bytes.NewReader(bytes.Repeat([]byte{0x68}, 32*20)),
			Writable:   true,
		})
		require.NoError(t, err)
		issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/views/inbox")
		require.NoError(t, err)
		ctx := httpd.WithWebSessionRevalidation(t.Context(), manager, issued.Cookie, issued.Session)
		now = now.Add(httpd.WebSessionTTL)
		assertStreamRejectsInvalidatedSession(ctx, t)
	})

	t.Run("token revocation", func(t *testing.T) {
		store := testfix.OpenStore(t)
		token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
			PlaintextToken: "user-a-token",
			Actor:          "user-a",
			AdminActor:     db.BootstrapActor,
		})
		require.NoError(t, err)
		manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
			Origin:     "http://127.0.0.1:29123",
			InstanceID: "instance_c",
			Entropy:    bytes.NewReader(bytes.Repeat([]byte{0x69}, 32*20)),
			Writable:   true,
			Auth:       config.AuthConfig{RequireTokenIdentity: true},
			DB:         store,
		})
		require.NoError(t, err)
		issued, err := manager.Login(t.Context(), "user-a-token", "/views/inbox")
		require.NoError(t, err)
		ctx := httpd.WithWebSessionRevalidation(t.Context(), manager, issued.Cookie, issued.Session)
		_, _, err = store.RevokeAPIToken(t.Context(), token.ID, db.BootstrapActor)
		require.NoError(t, err)
		assertStreamRejectsInvalidatedSession(ctx, t)
	})
}

func assertStreamRejectsInvalidatedSession(ctx context.Context, t *testing.T) {
	t.Helper()
	response := httptest.NewRecorder()
	messages := make(chan httpd.StreamMsg, 1)
	messages <- httpd.StreamMsg{Kind: "reset", ResetID: 17}
	runLivePhase(ctx, livePhaseDeps{
		w: response, flusher: response, ch: messages,
	}, 0, 0)
	assert.Empty(t, response.Body.String())
}
