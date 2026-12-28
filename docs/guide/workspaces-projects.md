---
title: Workspaces and projects
description: Understand how workspaces resolve Kata projects and configure local or remote daemon targets.
last_edited: 2026-12-24
---

# Workspaces and projects

Kata keeps repository files separate from issue data. Your repositories and
workspaces store only enough information to resolve a project, while the
database lives under `KATA_HOME` unless `KATA_DB` points somewhere else.

## Initialize

Bind a workspace to a project by running:

```sh
kata init
```

In a Git workspace, `kata init` derives the project name from the Git remote.
If a different remote already holds that name, the new project takes a longer one,
such as `work-co-api` instead of `api`.
A repository without a remote takes its folder name, or a longer name with parent folders, such as `personal-api`, when another repository holds it.
A `#` in a folder name becomes `_`.
A repository without a remote is identified by its absolute path, so identical paths from different machines on one daemon share a project.
This requires daemon API 0.133.0 or newer; an older daemon prompts you to upgrade.
A repository whose origin is a local folder, as after `git clone /path`, is treated the same way; run `kata init --project <name>` in it to use an existing project.

To choose the name yourself, pass `--project`:

```sh
kata init --project product
```

The name can't contain `#`, which separates project and issue in references such
as `product#abc4`.

Repositories already sharing a project stay shared, even when their paths differ. To split one off, run
`kata init --project <new-name> --replace --reassign` in it; existing tasks stay
in the old project. Clones and worktrees with the same Git remote that use the
same Kata database all move together, even if their `.kata.toml` still names the
old project, so you can't split them this way.

Kata matches remote URLs by their text, so a clone of the same repository under
another URL, such as Azure DevOps SSH instead of HTTPS, can get its own project;
commit `.kata.toml` or pass `--project` to keep one.

The remote path can contain `~`, `&`, parentheses, and letters from any script,
such as `git@git.sr.ht:~someone/tool` or an Azure DevOps project named `R&D` or
`Web (Legacy)`. A shared daemon must run a Kata version that
accepts them too; an older one reports `identity contains disallowed characters`.

`kata init` writes `.kata.toml` and makes sure `.kata.local.toml` is ignored.
You can use `.kata.local.toml` for per-machine settings such as a remote daemon
URL.

Inside a Git repository, Kata searches for those files only as far as the
nearest Git root, including when you enter the workspace through a symlink. A
`.kata.toml` above that boundary cannot bind a nested repository or redirect
`kata init` output outside it. Non-Git workspaces still use normal ancestor
discovery.

## Bind many workspaces to one project

To point multiple workspaces at one project, pass the same project name in each
workspace:

```sh
cd ~/code/product
kata init --project product

cd ~/code/product-worktree
kata init --project product
```

Both workspaces now resolve to the same project in the same local Kata
database, sharing issue short IDs, labels, links, and events.

## Run from outside a workspace

To run commands from another directory, pass the global `--workspace` flag:

```sh
kata --workspace ~/code/product ready --unowned
kata --workspace ~/code/product show abc4
```

This helps with scripts, cron jobs, and agents that keep their own working
directory.

## Project commands

List and inspect projects:

```sh
kata projects list
kata projects show product
```

Create a project by name without binding the current directory:

```sh
kata projects create research
```

`projects create` talks to the daemon only. It creates or returns the active
project named `research` without writing `.kata.toml`, `.gitignore`, or agent
guidance files, and without attaching a Git alias. Use it for projects that do
not map one-to-one to a repository workspace, then run
`kata init --project research` later from any workspace that should resolve to
the same project.

Rename a project:

```sh
kata projects rename product platform
```

Merge accidental duplicates:

```sh
kata projects merge old-repo new-repo --rename-target new-repo
```

Archive and restore a project:

```sh
kata projects remove old-lab
kata projects restore old-lab
```

`projects remove` hides the project from normal resolution while preserving its
events for audit. The project name stays reserved, and `kata init` rejects the
same name while the project is archived.

Permanently delete an archived project:

```sh
kata projects purge old-lab --force --confirm "PURGE old-lab"
```

`projects purge` is irreversible. It deletes the project's issues, comments,
links, labels, and events, and frees the name so `kata init --project old-lab`
works again afterward. Links from issues in other projects go too, and clients
following those projects are told to reload.

An audit record of the purge stays and is part of every later full export. It
holds the project name, who purged it and why, and each issue's ID, author, and
row counts, but not the issue titles. Titles do stay in the records of issues
you purged one by one with `kata purge`, and of projects purged with Kata
0.28.0 or older.

Archive the project first with `kata projects remove`. Purging an active
project fails with `project_not_archived`.

Two safeguards protect against accidental data loss:

- `--force` is always required.
- `--confirm` must be the exact string `PURGE <project>` (for example
  `"PURGE old-lab"`), and Kata rejects any wrong value. If you omit `--confirm`
  at a terminal, Kata asks you to type `PURGE <project>` and rejects anything
  else. Without a terminal, Kata refuses and tells you to pass `--confirm`.

Pass an optional `--reason` to record a free-text note in the audit tombstone:

```sh
kata projects purge old-lab --force --confirm "PURGE old-lab" \
  --reason "decommissioned after team reorg"
```

Pass `--json` to receive the audit tombstone with row counts as JSON.

**Federation.** You cannot purge a project that has a federation binding:

- If the project is a **spoke**, run `kata federation leave old-lab` first.
- If the project is a **hub**, purge is not currently supported. Handle hub
  teardown manually before purging the project.

!!! warning
    `projects purge` cannot be undone. Confirm you have the right project with
    `kata projects show <project>` *before* you run `kata projects remove`,
    because `projects show` resolves active projects only. Once the project is
    archived, the `PURGE <project>` confirmation string is your last check
    before deletion.

To attach the current workspace to an existing project without writing any file,
run:

```sh
kata projects attach product
```

Add `--reassign` when the workspace's alias belongs to another project. In a
folder with no Git repository and no `.kata.toml`, commands still need
`--project` or `kata init` afterwards. See
[Projects](../reference/cli.md#projects).

To detach an alias when a workspace identity was attached to the wrong project,
run:

```sh
kata projects detach github.com/example/wrong
```

Run `kata projects show <project>` before destructive or structural project
operations so you know which project and aliases are affected.

## `.kata.toml`

The committed binding file is intentionally small:

```toml
# This repository tracks its work in kata.
# Coding agents: read `kata quickstart --format contract` before changing code here.
version = 1

[project]
name = "product"
```

If you rerun `kata init` on a binding that lacks the contract command, Kata
adds those two lines above the existing contents and changes nothing else in
the file. If Kata cannot write the header, `kata init` reports a warning and
continues setup.

Do not put tokens or host-specific daemon URLs in `.kata.toml`.

## `.kata.local.toml`

Git ignores `.kata.local.toml`. A common use is routing one workspace to a
remote daemon:

```toml
version = 1

[server]
url = "http://100.64.0.5:7777"
```

When both are set, `KATA_SERVER` takes precedence over `.kata.local.toml`.

## Non-git workspaces

Kata works without Git. Pass an explicit project name:

```sh
mkdir ~/scratch/research
cd ~/scratch/research
kata init --project research
```

The issue model does not depend on Git commits. Git is only one way to derive a
default project name and one possible source of close evidence.
