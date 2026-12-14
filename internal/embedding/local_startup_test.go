package embedding

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"
)

func TestResolveLocalDoesNotDownloadWithoutConfirmation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	endpointCalls := 0
	got, err := ResolveLocal(t.Context(), "nomic-embed-text", func(context.Context, embedlocal.Options) (string, error) {
		endpointCalls++
		return "", embedlocal.ErrNotFound
	}, embedlocal.Install, nil)
	require.Empty(t, got)
	require.Error(t, err)
	require.False(t, errors.Is(err, embedlocal.ErrNotFound))
	require.ErrorContains(t, err, "provide Confirm")
	require.Zero(t, endpointCalls)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		info, err := entry.Info()
		require.NoError(t, err)
		require.False(t, info.IsDir())
		require.Zero(t, info.Size())
	}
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

func TestResolveLocalInstallsSelectedModel(t *testing.T) {
	calls := 0
	endpoint := func(_ context.Context, opts embedlocal.Options) (string, error) {
		calls++
		require.True(t, opts.SkipOllama)
		require.Equal(t, "/example/kennembed", opts.Executable)
		require.Equal(t, embedlocal.Granite30MModel, opts.DefaultModel)
		return "http://127.0.0.1:1234", nil
	}
	install := func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		require.Equal(t, embedlocal.Granite30MModel, opts.Model)
		return embedlocal.Installation{Executable: "/example/kennembed"}, nil
	}
	url, err := ResolveLocal(t.Context(), embedlocal.Granite30MModel, endpoint, install, nil)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:1234", url)
	require.Equal(t, 1, calls)
}

func TestResolveLocalChecksSelectedModelBeforeUsingRunningServer(t *testing.T) {
	installed := false
	endpoint := func(_ context.Context, opts embedlocal.Options) (string, error) {
		require.True(t, installed)
		require.True(t, opts.SkipOllama)
		require.Equal(t, "/example/kennembed", opts.Executable)
		require.Equal(t, embedlocal.Granite30MModel, opts.DefaultModel)
		return "http://127.0.0.1:1234", nil
	}
	install := func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		require.Equal(t, embedlocal.Granite30MModel, opts.Model)
		installed = true
		return embedlocal.Installation{Executable: "/example/kennembed"}, nil
	}
	url, err := ResolveLocal(t.Context(), embedlocal.Granite30MModel, endpoint, install, nil)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:1234", url)
}
