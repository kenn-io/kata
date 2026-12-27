package embedding

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
)

func TestLocalMissingFiles(t *testing.T) {
	t.Run("endpoint permission denied", func(t *testing.T) {
		client, err := New(Config{Model: embedlocal.Granite30MModel, Dims: 384, Endpoint: func(context.Context) (string, error) { return "", os.ErrPermission }})
		require.NoError(t, err)
		_, err = client.EmbedQuery(t.Context(), []string{"login"})
		require.ErrorIs(t, err, os.ErrPermission)
		require.NotContains(t, err.Error(), "on its own")
	})
	t.Run("missing model", func(t *testing.T) {
		if _, err := embedassets.CurrentBundle(); err != nil {
			t.Skip("no built-in server for this platform")
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		offline := errors.New("offline")
		client, err := New(Config{Model: embedlocal.Granite30MModel, Dims: 384,
			Endpoint: func(ctx context.Context) (string, error) {
				return ResolveLocal(ctx, embedlocal.Granite30MModel, embedlocal.Endpoint, embedlocal.Install)
			},
			Restore: func(context.Context) error { return offline },
		})
		require.NoError(t, err)
		_, err = client.Embed(t.Context(), []string{"document"})
		require.ErrorIs(t, err, ErrModelMissing)
		_, err = client.EmbedQuery(t.Context(), []string{"login"})
		require.ErrorIs(t, err, ErrModelMissing)
		require.ErrorContains(t, err, "local search model isn't ready yet")
		require.ErrorIs(t, client.Restore(t.Context()), offline)
		_, err = client.EmbedQuery(t.Context(), []string{"login"})
		require.ErrorIs(t, err, offline)
	})
}

func TestQueryDuringLocalInstall(t *testing.T) {
	if _, err := embedassets.CurrentBundle(); err != nil {
		t.Skip("no built-in server for this platform")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".install-active"), 0o700))
	release, err := (daemon.RuntimeStore{Dir: dir, Prefix: "kit-embed-install"}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(release)
	status, err := embedlocal.Inspect(t.Context(), embedlocal.Options{Model: embedlocal.Granite30MModel, SkipOllama: true})
	require.NoError(t, err)
	require.True(t, status.Installing)
	client, err := New(Config{Model: embedlocal.Granite30MModel, Dims: 384, Endpoint: func(ctx context.Context) (string, error) {
		return ResolveLocal(ctx, embedlocal.Granite30MModel, embedlocal.Endpoint, embedlocal.Install)
	}})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err = client.EmbedQuery(ctx, []string{"login"})
	require.ErrorIs(t, err, ErrModelMissing)
}

func TestInstallLocalCallbacks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	expectedDir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	var downloaded, total int64
	install := func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		require.Equal(t, expectedDir, opts.DataDir)
		require.Equal(t, embedlocal.Granite30MModel, opts.Model)
		approved, err := opts.Confirm(ctx, 200)
		require.NoError(t, err)
		require.True(t, approved)
		opts.Progress(50, 200)
		return embedlocal.Installation{Executable: "/example/kennembed"}, nil
	}
	installed, err := InstallLocal(t.Context(), embedlocal.Granite30MModel, install, func(_ context.Context, size int64) (bool, error) {
		return size == 200, nil
	}, func(done, size int64) { downloaded, total = done, size })
	require.NoError(t, err)
	require.Equal(t, "/example/kennembed", installed.Executable)
	require.EqualValues(t, 50, downloaded)
	require.EqualValues(t, 200, total)
}

func TestResolveLocalReusesRunningServer(t *testing.T) {
	endpoint := func(_ context.Context, opts embedlocal.Options) (string, error) {
		require.Equal(t, embedlocal.Options{SkipOllama: true}, opts)
		return "http://127.0.0.1:1234", nil
	}
	install := func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		t.Fatal("install called when server is running")
		return embedlocal.Installation{}, nil
	}
	url, err := ResolveLocal(t.Context(), embedlocal.Granite30MModel, endpoint, install)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:1234", url)
}

func TestResolveLocalReturnsEndpointError(t *testing.T) {
	want := errors.New("server unavailable")
	endpoint := func(context.Context, embedlocal.Options) (string, error) { return "", want }
	install := func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		t.Fatal("install called after endpoint error")
		return embedlocal.Installation{}, nil
	}
	_, err := ResolveLocal(t.Context(), embedlocal.Granite30MModel, endpoint, install)
	require.ErrorIs(t, err, want)
}

func TestResolveLocalStartsInstalledServer(t *testing.T) {
	installed := false
	calls := 0
	endpoint := func(_ context.Context, opts embedlocal.Options) (string, error) {
		calls++
		if calls == 1 {
			require.Equal(t, embedlocal.Options{SkipOllama: true}, opts)
			return "", embedlocal.ErrNotFound
		}
		require.True(t, installed)
		require.Equal(t, embedlocal.Options{SkipOllama: true, Executable: "/example/kennembed"}, opts)
		return "http://127.0.0.1:1234", nil
	}
	install := func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		require.Equal(t, embedlocal.Granite30MModel, opts.Model)
		installed = true
		return embedlocal.Installation{Executable: "/example/kennembed"}, nil
	}
	url, err := ResolveLocal(t.Context(), embedlocal.Granite30MModel, endpoint, install)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:1234", url)
	require.Equal(t, 2, calls)
}

func TestRestoreLocalChecksBeforeInstall(t *testing.T) {
	missing := int64(200)
	inspect := func(_ context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
		require.True(t, opts.SkipOllama)
		return embedlocal.Status{DownloadBytes: missing}, nil
	}
	calls := 0
	install := func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		calls++
		yes, err := opts.Confirm(ctx, missing)
		require.NoError(t, err)
		require.True(t, yes)
		missing = 0
		return embedlocal.Installation{}, nil
	}
	restore := func() { require.NoError(t, RestoreLocal(t.Context(), embedlocal.Granite30MModel, inspect, install)) }
	restore()
	restore()
	require.Equal(t, 1, calls)
}
