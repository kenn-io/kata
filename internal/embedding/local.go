package embedding

import (
	"context"
	"errors"

	"go.kenn.io/kit/embedlocal"
)

// ErrModelMissing means the local server needs files that only the background worker downloads.
var ErrModelMissing = errors.New("local search model files are missing")

// ResolveLocal finds the shared server or starts it from installed assets.
// Only the background worker downloads missing files.
func ResolveLocal(ctx context.Context, model string, endpoint func(context.Context, embedlocal.Options) (string, error), install func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)) (string, error) {
	url, err := endpoint(ctx, embedlocal.Options{SkipOllama: true})
	if !errors.Is(err, embedlocal.ErrNotFound) {
		return url, err
	}
	installed, err := InstallLocal(ctx, model, unlessInstalling(install), func(context.Context, int64) (bool, error) { return false, ErrModelMissing }, nil)
	if err != nil {
		return "", err
	}
	return endpoint(ctx, embedlocal.Options{SkipOllama: true, Executable: installed.Executable})
}

// unlessInstalling refuses instead of waiting while another installer holds kit's lock.
func unlessInstalling(install func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)) func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
	return func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		status, err := embedlocal.Inspect(ctx, embedlocal.Options{DataDir: opts.DataDir, Model: opts.Model, SkipOllama: true})
		if err != nil {
			return embedlocal.Installation{}, err
		}
		if status.Installing {
			return embedlocal.Installation{}, ErrModelMissing
		}
		return install(ctx, opts)
	}
}

// RestoreLocal checks for missing assets before taking the installation lock.
func RestoreLocal(ctx context.Context, model string, inspect func(context.Context, embedlocal.Options) (embedlocal.Status, error), install func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)) error {
	status, err := inspect(ctx, embedlocal.Options{Model: model, SkipOllama: true})
	if err != nil || status.DownloadBytes == 0 {
		return err
	}
	_, err = InstallLocal(ctx, model, install, ApproveDownload, nil)
	return err
}

// ApproveDownload allows the built-in model to be restored while local search is on.
func ApproveDownload(context.Context, int64) (bool, error) { return true, nil }

// InstallLocal installs or reuses local assets with the caller's callbacks.
func InstallLocal(ctx context.Context, model string, install func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error), confirm func(context.Context, int64) (bool, error), progress func(int64, int64)) (embedlocal.Installation, error) {
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return embedlocal.Installation{}, err
	}
	return install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model, Confirm: confirm, Progress: progress})
}
