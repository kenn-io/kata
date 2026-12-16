# Deploying docs

The public docs site is a static Zensical build written to `docs/site/` alongside
its runtime Vercel routing configuration in `docs/vercel.json`.

## Build and verify locally

Install the Python docs toolchain, hydrate screenshots from the `docs-assets`
branch, and run the full build and validation suite:

```sh
make docs-install
bash docs/screenshots/hydrate-assets.sh --force
make docs-check
```

`make docs-build` runs `docs/zensical-docs.sh build` and writes the assembled
site to `docs/site/`. The build wrapper also copies every nav-listed Markdown
document into `docs/site/`, so `/docs/get-started/quickstart.md` serves the
Markdown source beside `/docs/get-started/quickstart/`.

`make docs-preview` serves `docs/site/` locally at `http://127.0.0.1:8000`.

## Repository config

`docs/vercel.json` holds only runtime serving configuration (`framework: null`
and the legacy-route and installer redirects) for the prebuilt static output in
`docs/site/`:

```json
{
  "$schema": "https://openapi.vercel.sh/vercel.json",
  "framework": null,
  "redirects": []
}
```

The docs directory carries its own uv project metadata in `docs/pyproject.toml`
and `docs/uv.lock`, and Zensical configuration in `docs/zensical.toml`. Update
`docs/pyproject.toml` and refresh `docs/uv.lock` together whenever the docs
toolchain changes.

`docs/zensical-docs.sh` stages a sanitized docs tree for the build, retaining
hydrated screenshots while excluding generated output, editor state, backups,
caches, test artifacts, and machine-local configuration.

## Updating screenshots

Regenerate and push the orphan `docs-assets` branch with:

```sh
make docs-assets-branch
```

Builds hydrate ignored screenshots from `docs-assets` into
`docs/assets/screenshots/`.
