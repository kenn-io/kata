package client_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/pkg/client"
)

func TestDiscoverCatalogCertificate(t *testing.T) {
	home := isolateKataHome(t)
	var leaked atomic.Bool
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	t.Cleanup(other.Close)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer redirect" {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"example"}`)
	}))
	t.Cleanup(server.Close)
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"kata.example.test"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	require.NoError(t, err)
	different := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	ping := func(rawURL, fields string) error {
		t.Helper()
		writeDaemonCatalog(t, home, fmt.Sprintf("[[daemon]]\nname='team'\nurl=%q\n%s", rawURL, fields))
		c, err := client.Discover(t.Context(), client.DiscoverOptions{Daemon: "team"})
		require.NoError(t, err)
		info, err := c.Ping(t.Context())
		if err == nil {
			require.Equal(t, "kata", info.Service)
		}
		return err
	}
	require.NoError(t, ping(server.URL, fmt.Sprintf("certificate=%q", different+cert)))
	writeDaemonCatalog(t, home, fmt.Sprintf("[[daemon]]\nname='team'\nurl=%q\ncertificate=%q\ncredential_provider=['unused-helper','example-argument']\n", server.URL, cert))
	entries, err := client.DaemonCatalog()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, cert, entries[0].Certificate)
	assert.True(t, entries[0].HasToken)
	assert.Equal(t, client.TokenSourceProvider, entries[0].TokenSource)
	assert.NotContains(t, fmt.Sprint(entries), "example-argument")
	for _, malformed := range []string{"junk\n" + cert, cert + "junk", "-----BEGIN CERTIFICATE-----\nnot-pem\n" + cert, cert + "-----BEGIN PRIVATE KEY-----\nYQ==\n-----END PRIVATE KEY-----"} {
		writeDaemonCatalog(t, home, fmt.Sprintf("[[daemon]]\nname='team'\nurl=%q\ncertificate=%q", server.URL, malformed))
		_, err := client.DaemonCatalog()
		require.ErrorContains(t, err, "certificate")
	}
	require.ErrorAs(t, ping(server.URL, ""), new(x509.UnknownAuthorityError))
	require.ErrorAs(t, ping(strings.Replace(server.URL, "127.0.0.1", "localhost", 1), fmt.Sprintf("certificate=%q", cert)), new(x509.HostnameError))
	require.ErrorContains(t, ping(server.URL, fmt.Sprintf("certificate=%q\ntoken='redirect'", cert)), "origin")
	assert.False(t, leaked.Load())

	// Give the default transport an independent trust path to this server.
	// Supplying a different pin must replace that trust, even with an override.
	original := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = original })
	t.Setenv("KATA_AUTH_TOKEN", "override")
	require.NoError(t, ping(server.URL, ""))
	require.NoError(t, ping(server.URL, fmt.Sprintf("certificate=%q\ncredential_provider=['unused-helper']", cert)))
	require.ErrorAs(t, ping(server.URL, fmt.Sprintf("certificate=%q", different)), new(x509.UnknownAuthorityError))
}
