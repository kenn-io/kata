---
title: Issue attachments
description: Attach files through Docbank and view images and videos in Kata.
last_edited: 2026-12-23
---

# Issue attachments

Attach screenshots, recordings, and other files in the web UI or with
`kata docbank attachments`. Kata stores one reference per file in issue
metadata, while [Docbank](https://github.com/kenn-io/docbank) stores the bytes.
Only references federate. Attachments require Kata 0.21.0 or later.

## Configure the daemon

Choose a Docbank vault whose contents you can share with every full-access
issue reader and metadata writer served by this daemon. A metadata writer who
can see every project on the daemon can reference any content version in that
vault, and any reader of that issue can fetch it through Kata. Folders organize
files; use separate vaults for different audiences. Callers restricted to an
issue subtree, narrowed with `X-Kata-Project-Scope`, or hidden from any project
by team visibility cannot link existing Docbank files or write raw
`attachment.*` metadata; they can still upload new attachments, download
attachments already on accessible issues, and unlink attachments.

`kata docbank setup` turns attachments on for the current `KATA_HOME` and
restarts its running daemons. Run it on each daemon that uploads or serves
files.

### Connect from the web UI

When Docbank is installed on the daemon's machine, a daemon administrator can
connect it without a terminal from **Settings › Attachments**. Kata shows the
same shared-vault warning as setup, then runs `kata docbank setup --yes`, which
starts Docbank if it isn't running, and restarts the daemon. Everyone using the
daemon disconnects briefly, and anyone who signs in with a token enters it
again.

A task offers the same **Connect Docbank** button only after an upload,
preview, or download in its **Attachments** section fails because this daemon
has no Docbank. Tasks show those controls without a local Docbank only when the
daemon has an enabled spoke. On a daemon with neither, tasks hide attachment
controls, so use Settings.

When Docbank isn't on the machine, Kata shows the setup command instead of
**Connect Docbank**. When Docbank is there but the daemon can't restart itself,
such as under socket activation, Kata shows this section to add to the daemon's
`config.toml`:

```toml
[docbank]
local = true
```

Then stop and start Kata the way you first started it, such as through its
service manager.

A task in a shared project stores its files on the project's hub, so its error
names `kata docbank setup` for the hub and offers no button.

### Connect from the terminal

For a Docbank on the same machine, run:

```sh
kata docbank setup [--folder /kata]
```

Setup then performs these steps:

1. Prints the shared-vault warning with the vault path and asks once. Without a
   terminal, pass `--yes` to skip the question.
2. Checks that the Docbank in `DOCBANK_HOME` (default `~/.docbank`) answers
   with its API key. If Docbank is not running, setup starts it with
   `docbank daemon start`, so `docbank` must be on `PATH`. Nothing starts
   before you approve.
3. Adds `[docbank]` with `local = true`, `home` (the resolved physical vault
   directory), and `folder` to `<KATA_HOME>/config.toml`, restarts running
   daemons, and verifies that a running daemon uses that vault.

Setup does not edit Docbank's config or store a key.

Because setup saves `home` in `[docbank]`, the daemon stays pinned to that
vault across restarts and reboots even when `DOCBANK_HOME` is unset or differs
in the daemon's environment (unless a `url` or `KATA_DOCBANK_URL` overrides
local mode). If `config.toml` already has an unpinned `local = true` section or
a different `home`, or if a running daemon reports a different vault or cannot
be verified, setup stops with an error instead of confirming the wrong vault.
`kata doctor` also reports the local vault path.

Older Kata versions don't know `home` and refuse to start while it is in
`config.toml`. Before you go back to one, remove the `home` line. That version
then picks the vault from `DOCBANK_HOME` again, or `~/.docbank`, so set
`DOCBANK_HOME` in the daemon's environment if you use another vault.

For a Docbank on another host, or a local one whose port and key you already
fixed in its config (loopback `http://127.0.0.1:<port>` is allowed), run:

```sh
kata docbank setup --url https://docbank.example --key-file /path/to/docbank-key
```

Setup reads the key from `--key-file` (allowed only with `--url`), checks it
with an authenticated read of the Docbank's root folder, and adds `[docbank]`
with `url`, `api_key_file`, and `folder`.

To use a Docbank over plain HTTP on a trusted private network, add
`--trust-private-network` (allowed only with `--url`). Setup then also writes
`trust_private_network = true`:

```sh
kata docbank setup --url http://192.168.1.5:8080 --key-file /path/to/docbank-key --trust-private-network
```

Plain HTTP sends the API key and file contents unencrypted across that network.
Public IP addresses stay refused, but host names are not resolved, so the flag
trusts any host name; use it only for a Docbank on a network you trust.

Setup changes nothing while `KATA_DOCBANK_URL`, `KATA_DOCBANK_API_KEY_FILE`, `KATA_DOCBANK_FOLDER`, or `KATA_DOCBANK_TRUST_PRIVATE_NETWORK` is set, when `config.toml` already has a different `[docbank]` section, or when the Docbank check fails.

If you run setup again with the same settings, it reports that attachments are
already set up, writes nothing, and does not ask; it still checks Docbank and
starts it when it is not running. See the
[CLI reference](../reference/cli.md#issue-attachments) for flags and output.

To configure the daemon by hand for a Docbank on the same machine, add this
section to `<KATA_HOME>/config.toml` on each daemon that uploads or serves
files, then restart the daemon:

```toml
[docbank]
local = true
```

When `local = true` and no `url` or `KATA_DOCBANK_URL` is set, the daemon reads
the running Docbank's current address and API key on every request, so a
Docbank restart, reboot, or self-update needs no Kata change. When `home` is
set in `[docbank]`, Kata always uses that vault directory and ignores
`DOCBANK_HOME`. When `home` is omitted, Kata uses `DOCBANK_HOME` from the
daemon's environment, or `~/.docbank` when unset. When no Docbank is running,
the daemon runs `docbank daemon start` in the selected home, so `docbank` must
be on the daemon's `PATH`. `local` requires Docbank 0.16.0 or later, which can
prove it holds its key before Kata sends it.

See [Docbank attachments](../reference/configuration.md#docbank-attachments)
for how `local` combines with `url`, key settings, and `folder`.

To configure a Docbank on another host by hand, set a URL and key instead:

```toml
[docbank]
url = "https://docbank.example"
api_key_file = "/path/to/docbank-key"
folder = "/kata"
```

Make the key file private to the daemon user, following the [key file rules](../reference/configuration.md#credentials-and-batching). Restart after changing the section. Keys resolve on each request, so rotating the key needs no restart. HTTPS is required except on loopback. To use HTTP on a trusted private network, set `trust_private_network = true` in `[docbank]` or `KATA_DOCBANK_TRUST_PRIVATE_NETWORK=true` in the daemon environment. HTTP exposes the key and file contents to the network. See the [configuration reference](../reference/configuration.md#docbank-attachments) for credential precedence and environment overrides.

If the daemon cannot read its key, upload, content, and link requests return
`docbank_key_unavailable` (daemon API 0.44.0 or newer) without contacting
Docbank. Run `kata doctor` on the daemon host, or with a daemon-owner token, to
see which key source failed and why.

Without Docbank configured, references still appear in lists, and the web UI shows their names and details. Local upload and content requests return `docbank_not_configured`. A relayed project uses its origin's configuration instead, and returns `docbank_hub_not_configured` when the hub has none. If a referenced version is absent from the selected Docbank, reads return `attachment_content_missing`.

## Use attachments through project relays

New attachments for a shared project use the root hub's Docbank. Hub links must be inside the configured folder; move a file there before linking it. A folder of `/` exposes the entire vault. Add and link commands work on leaves and intermediate relays. Only the root needs
the Docbank key; every connection uses its own project enrollment credential.
Upgrade the CLI and every daemon on the path before using this feature.
An unsupported hop returns an explicit upgrade error.
When a spoke's federation is disabled, uploads and links return `503 federation_offline`, even if that spoke has a local Docbank. The browser shows attachment controls when the daemon has a local Docbank or any enabled spoke; individual requests can still fail when a project has no available route. Reads of unmarked references remain available from the local vault. After a spoke is detached, references to a different origin return `410 attachment_origin_unavailable` because the route to that origin is gone.

The root exposes its configured `folder` subtree to each enrolled project's
readers and metadata writers. This includes upload folders for other projects
under that same subtree. Use a separate Docbank instance or folder audience
when those files must not be shared. Forwarded links accept only files whose
live canonical path is inside the exposed folder, including links selected by
node ID or historical version. Moving a file outside that folder makes its
origin references unreadable to replicas; the owner can still read them. Membership checks and content reads are separate
Docbank operations; they do not provide an atomic folder ACL during moves.

An origin service uploads or resolves the file and returns a pinned descriptor.
The requesting daemon saves the issue reference locally, so it can be cited in
an immediate close before metadata synchronization reaches the root. For a new
issue, the replica synchronizes pending project events before forwarding an
upload or link when its upstream has not seen the issue yet.

Shared-project references carry the root Kata instance UID in `origin`. Every
replica stores the same value. Standalone references have no origin marker and
continue to use the serving daemon's local Docbank after sharing or adoption.
Restored copies and their existing relays resolve references from former identities in the restored root’s configured Docbank.
To make those files available on other replicas, copy or link them into the
root's vault and add new shared references. On a hub, `reuse_existing` creates
an origin-marked reference when the only match is an unmarked reference, so
other replicas can read the new link. A marked
reference never falls back to a different local vault: an unreachable upstream
returns `federation_offline`; a missing or changed route is an explicit origin
error; a missing version at a reachable origin remains
`attachment_content_missing`.

Uploads and Docbank links record the file's lowercase hex SHA-256 digest in
`sha256` alongside `size`. Local origin reads require valid blob hash and size
headers from Docbank; the root checks both against its immutable version catalog
and the requested checksum, relays verify the checksum and stream while
forwarding, and the serving daemon checks both against the saved reference
before sending headers. Each hop verifies the hash and actual byte count while
streaming, withholding the final chunk until both match. Invalid headers or a
size or checksum disagreement return `attachment_content_invalid`. A failure
after streaming starts aborts the response; it does not publish a complete
successful file. Older upstream hubs or relays that omit `X-Docbank-Blob-*`
headers continue streaming during mixed-version upgrades, and legacy unmarked
references retain local resolution.

Signed uploads use bounded temporary disk files for digest verification at
each hop. The 256 MiB file limit remains. Transfer failures or a denied final
metadata write can leave an unreferenced Docbank version; Docbank retention
owns those bytes. A lost upload response can create another reference on retry.

## Add, read, and remove files

```sh
kata docbank attachments add abc4 screenshot.png recording.mp4
kata docbank attachments ls abc4
kata docbank attachments get abc4 <attachment-id-or-suffix> -o screenshot.png
kata docbank attachments rm abc4 <attachment-id-or-suffix>
```

Each upload gets a new ID by default. After a lost response, pass
`add --reuse-existing` to return an existing reference if the upload resolves
to the same immutable Docbank version. The reused reference keeps its original
metadata, including name and size. Moving, trashing, or replacing the Docbank
file between attempts can make a retry resolve another version and create
another reference. Failed uploads add no reference.

Downloads check the bytes against Docbank's `X-Docbank-Blob-Hash` header and
check the byte count against the reference before publishing the destination.
To replace an existing file, pass `--force`.

Removing an attachment drops the reference. Docbank retains the bytes under its
own retention rules.

## Link a file already in Docbank

To link an existing file without downloading or uploading its bytes, run:

```sh
kata docbank attachments link abc4 /reports/report.pdf
kata docbank attachments link abc4 42 --version 6f1c2e8a-2222-4222-8222-222222222222
```

Pass one positive node ID or an absolute Docbank path. The link pins the
current content version by default, and `--version UUID` selects an older
version of that same node.

Linking requires daemon API 0.38.0 or newer, and requires access to every
project on the daemon. Issue-scoped tokens receive `403
scoped_operation_forbidden`, and callers restricted by team visibility or
`X-Kata-Project-Scope` receive `403 docbank_link_forbidden`. Restricted callers
can still upload new files with `kata docbank attachments add`.

In a shared project, upgrade Kata on your computer, any relay between, and the
hub. When an older computer or relay shares only some of the hub's projects, an
upgraded hub refuses its links, and the command fails with `502
hub_credential_rejected`. The credential is fine; upgrade that computer or
relay. Uploads and downloads keep working meanwhile.

Kata refuses directories, trashed files, versions belonging to another node,
and file names that fail the same rules as uploads. Names must be valid UTF-8,
contain 1 to 255 bytes, and contain no `/`, `\`, or control characters; `.` and
`..` are invalid. A missing Docbank file or version returns 404
`docbank_not_found`, and a trashed node returns 410
`attachment_content_missing`.

Each link adds a new reference by default, even when that version is already
attached. Pass `link --reuse-existing` to return the smallest existing
attachment ID for the selected version, or create one if no reference exists.
`link --reuse-existing` requires daemon API 0.39.0 or newer, and
`add --reuse-existing` requires 0.47.0 or newer. API clients can set
`reuse_existing` on either route. Since API 0.47.0, reuse returns
`attachment_invalid` if the issue has a reference the daemon cannot read.
Remove extra references with `rm`.

The saved name and size come from link time. Later changes in Docbank leave the
reference pinned to the selected version.

## Cite a document when closing work

To use an attachment as completion evidence for a document deliverable, run:

```sh
kata close abc4 --done -m "Delivered the report and checked its final contents." \
  --docbank /reports/report.pdf
```

Repeat `--docbank` for several files. Each value accepts a node ID or absolute
Docbank path and pins its current version, and repeated selectors for the same
version produce one evidence item. You can combine other done-compatible
evidence flags with it. This workflow requires daemon API 0.39.0 or newer.

Kata validates all local arguments before linking. If a link fails, the issue
stays open and the error lists every attachment ID already linked. Retry while
those versions remain current to reuse their references. A moving path can
select a newer version on retry; use the returned full ID for stable retries.

For a historical version, a dry run, a revision guard, or a keyed retry, link
first and close explicitly:

```sh
kata docbank attachments link abc4 42 --version 6f1c2e8a-2222-4222-8222-222222222222
kata close abc4 --done -m "Delivered the report and checked its final contents." \
  --evidence attachment:<full-attachment-id> --idempotency-key report-close
```

`attachment:<id-or-unique-suffix>` requires a valid reference on the issue.

The close checks the reference inside the same transaction and needs no Docbank
connection. A successful keyed retry accepts the original full ID even after
its reference is removed; resolve suffixes before removal. `--docbank` cannot
combine with `--dry-run` (or `--dry`), `--if-match`, or
`--idempotency-key`, and is available only for `done`.

`kata tui` offers the same citation in its close form. Press `V` on an issue in
the list or detail view to open the form on any daemon. `x` closes at once and
shows the form only when the daemon requires evidence for a close (for example
with an issue-scoped credential). Undoing a reopen and completing it as `done`
opens the same form. While the reason is `done` and the issue has valid
attachment references, an **Attachment evidence** row starts at `none`; press
left and right to step through the attachments, showing the name and size in
bytes. Kata cites the chosen file next to any typed evidence, or alone when the
evidence value is left empty. Other reasons do not show the choice. The events
tab names the cited file in the close row, with `(removed)` or `(changed)` when
the issue's reference no longer matches the file the close froze.

Close history freezes the name, media type, size, and content version. The web
UI links to the attachment panel only while the current reference still names
that version. Removed or changed references keep their frozen description, and
`kata show` displays these details for closed issues.

## Use attachments in `kata tui`

`kata tui` lists an issue's attachments and moves files in and out of them when
the daemon offers attachments, the same condition that shows the attachment
panel in the web UI. Without it, the issue detail has no Attachments section and
the keys below do nothing.

With valid attachment references, the issue detail shows an **Attachments**
section between the body and the children, with each file's name, media type,
and size. Press `tab` or `shift+tab` to focus it, and `j` and `k` to move the
cursor.

| Key | Where | Action |
|---|---|---|
| `U` | Anywhere in the issue detail | Opens a path prompt, then uploads that file. The attachment takes the file's base name. |
| `w` | An attachment focused | Opens a path prompt, then saves the attachment's content to that path. |
| `delete` / `backspace` | An attachment focused | Asks for `y` or `n`, then unlinks the attachment. |

Paths accept a leading `~/`; a relative path starts from the directory where you
ran `kata tui`. Uploads and saves stream the file, so size is limited only by
the daemon's 256 MiB upload limit. Daemon errors, such as `attachment_too_large`
or `docbank_unreachable`, appear in the prompt, which stays open for another
path. Press `esc` while a transfer runs to cancel it; a cancelled save leaves no
partial file. A transfer ends whenever its prompt closes, for example when the
credential expires or the daemon stops offering attachments. A cancelled upload
may already have reached the daemon, so Kata reports that the file may be
attached and reloads the issue. `ctrl+c` and `q` still quit, and cancel the
transfer first. A file that cannot be read locally sends nothing and keeps your
undo history.

Saving refuses a destination that already exists and leaves it untouched. Kata
writes the content to a temporary file beside the destination, checks that its
size matches the reference, and only then moves it into place.

Unlinking clears the issue's reference, as `kata docbank attachments rm` does;
the stored file stays in Docbank. It is guarded by the issue revision, so it
fails if the issue changed since the detail loaded. Read-only issue-scoped
credentials can save attachments, but cannot upload or unlink.

## Read references as metadata

Each file uses an `attachment.<ULID>` key with `name`, `media_type`, `size`, and `docbank_version` fields, plus optional `origin` for origin-routed references. An absent marker keeps local resolution. These are ordinary opaque metadata keys. The browser checks field types for display; the daemon validates the full reference when serving content. Version reuse compares both origin and content version.

```sh
kata meta get abc4
kata meta get abc4 attachment.<ULID>
kata meta unset abc4 attachment.<ULID>
```

## Limits and display

Uploads are limited to 256 MiB per file. Kata determines media types from
filename extensions, and other types download as `application/octet-stream`.

On an issue, select **Attach files** and choose one or more files. Each file
shows its progress or error. Upload controls require a writable, current
session and stay disabled while a mutation is pending. New entries arrive
through the normal issue refresh.

Select **Preview** for PNG, JPEG, GIF, and WebP images up to 20 MiB, or
**Play** for MP4, M4V, QuickTime, WebM, and Ogg videos up to 100 MiB. Playback
depends on browser codec support. Downloads are available up to 100 MiB, and
larger files show a `kata docbank attachments get` hint. SVG and unknown types
download.
