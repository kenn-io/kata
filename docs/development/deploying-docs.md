# Deploying docs

Production deploys run through the external publishing pipeline, which builds
`docs/site/` with `make docs-install`, `bash docs/screenshots/hydrate-assets.sh --force`,
and `make docs-check`, then publishes that prebuilt static output with
`docs/vercel.json`. There is no local deploy command in this repository.

## Build and verify locally

Install the Python docs toolchain, hydrate screenshots from the `docs-assets`
branch, and run the full build and validation suite:

```sh
make docs-install
bash docs/screenshots/hydrate-assets.sh --force
make docs-check
```

`make docs-build` runs `docs/zensical-docs.sh build` against the screenshots
already on disk and writes the assembled site to `docs/site/`. The build wrapper
also copies every nav-listed Markdown document into `docs/site/`, so
`/docs/get-started/quickstart.md` serves the Markdown source beside
`/docs/get-started/quickstart/`.

`make docs-preview` serves `docs/site/` locally at `http://127.0.0.1:8000`.

## Repository config

`docs/vercel.json` holds only runtime serving configuration (`framework: null`
and the installer and legacy-route redirects) for the prebuilt static output in
`docs/site/`.

The docs directory carries its own uv project metadata in `docs/pyproject.toml`
and `docs/uv.lock`, and Zensical configuration in `docs/zensical.toml`. Update
`docs/pyproject.toml` and refresh `docs/uv.lock` together whenever the docs
toolchain changes.

`docs/zensical-docs.sh` stages a sanitized docs tree for the build, retaining
hydrated screenshots while excluding generated output, editor state, backups,
caches, test artifacts, and machine-local configuration.

## Updating screenshots

Regenerate the local orphan `docs-assets` branch with the commands below. mise
asks you to trust the screenshot tools once per clone:

```sh
mise trust docs/screenshots/mise.toml
make docs-assets-branch
```

`make docs-assets-branch` updates only the local `docs-assets` branch. After
reviewing the generated files, push the branch with:

```sh
mise -C docs/screenshots run update-assets-branch -- --push
```

`make docs-check` and `bash docs/screenshots/hydrate-assets.sh` hydrate ignored
screenshots from `docs-assets` into `docs/assets/screenshots/`, while
`make docs-build` uses the screenshots already on disk.
