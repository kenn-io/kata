#!/usr/bin/env bash
# Generate TUI and federation TUI SVG screenshots from disposable simulated daemons.
set -euo pipefail

export TZ=UTC

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
FREEZE_CFG="$SCRIPT_DIR/freeze.json"
NORMALIZE_ANSI="$SCRIPT_DIR/normalize-ansi.py"
OUTPUT_DIR="$REPO_ROOT/docs/assets/screenshots"
WIDTH=120
HEIGHT=30
DEMO_HUB_AUTH_VALUE="demo-hub-auth-value"

usage() {
    cat <<EOF
Usage: $(basename "$0") [--out DIR]

Generate TUI hero and federation enrollment screenshots into DIR.
The workflow uses only temporary demo daemons and simulated project data.
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --out)
            [[ $# -ge 2 ]] || { echo "ERROR: --out requires a directory" >&2; exit 1; }
            OUTPUT_DIR="$2"
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "Unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

require_cmd() {
    if ! command -v "$1" >/dev/null 2>&1; then
        echo "ERROR: $1 is required for docs screenshot generation" >&2
        exit 1
    fi
}

wait_for_log() {
    local file="$1"
    local pattern="$2"
    local timeout="${3:-30}"
    for _ in $(seq 1 "$((timeout * 10))"); do
        if grep -q "$pattern" "$file" 2>/dev/null; then
            return 0
        fi
        sleep 0.1
    done
    if [[ -f "$file" ]]; then
        sed -n '1,120p' "$file" >&2
    fi
    echo "ERROR: timed out waiting for $pattern in $file" >&2
    exit 1
}

render_svg() {
    local name="$1"
    local frame="$FRAMES_DIR/${name}.ansi"
    local out="$OUTPUT_DIR/${name}.svg"
    if [[ ! -s "$frame" ]]; then
        echo "ERROR: missing or empty captured ANSI frame: $frame" >&2
        exit 1
    fi
    mkdir -p "$(dirname "$out")"
    python3 "$NORMALIZE_ANSI" <"$frame" |
        freeze -o "$out" --language ansi -c "$FREEZE_CFG"
    if [[ ! -s "$out" ]]; then
        echo "ERROR: freeze produced an empty SVG: $out" >&2
        exit 1
    fi
    echo "captured ${name}.svg"
}

create_demo_issue() {
    local title="$1"
    shift
    KATA_HOME="$SPOKE_HOME" \
    KATA_DB="$SPOKE_HOME/kata.db" \
    KATA_AUTHOR=demo-operator \
        "$KATA_BIN" --workspace "$SPOKE_WS" create "$title" --agent "$@" |
        awk '/^OK create / {print $3}'
}

TMP_ROOT=""
SPOKE_HOME=""
HUB_PID=""

cleanup() {
    set +e
    if [[ -n "${SPOKE_HOME:-}" && -n "${KATA_BIN:-}" && -x "${KATA_BIN:-}" ]]; then
        KATA_HOME="$SPOKE_HOME" KATA_DB="$SPOKE_HOME/kata.db" "$KATA_BIN" daemon stop >/dev/null 2>&1
    fi
    if [[ -n "${HUB_PID:-}" ]]; then
        kill "$HUB_PID" >/dev/null 2>&1
        wait "$HUB_PID" >/dev/null 2>&1
    fi
    [[ -n "${TMP_ROOT:-}" ]] && rm -rf "$TMP_ROOT"
}
trap cleanup EXIT

require_cmd go
require_cmd python3
require_cmd freeze

# Preserve explicit binary overrides, then scrub every inherited KATA_*
# variable before building or launching either disposable daemon so caller
# overrides like KATA_DB, KATA_DSN, KATA_SERVER, or KATA_AUTH_TOKEN cannot
# leak into temporary demo daemons or touch a developer's database.
KATA_BIN_OVERRIDE="${KATA_BIN:-}"
CAPTURE_BIN_OVERRIDE="${KATA_DOCS_TUI_CAPTURE_BIN:-}"
while IFS= read -r env_name; do
    case "$env_name" in
        KATA_*)
            unset "$env_name"
            ;;
    esac
done < <(compgen -e)

TMP_ROOT="$(mktemp -d)"
KATA_BIN="${KATA_BIN_OVERRIDE:-$TMP_ROOT/kata}"
CAPTURE_BIN="${CAPTURE_BIN_OVERRIDE:-$TMP_ROOT/docs-tui-screenshots}"
SPOKE_HOME="$TMP_ROOT/spoke-home"
HUB_HOME="$TMP_ROOT/hub-home"
SPOKE_WS="$TMP_ROOT/spoke-workspace"
HUB_WS="$TMP_ROOT/hub-workspace"
FRAMES_DIR="$TMP_ROOT/frames"
HUB_LOG="$TMP_ROOT/hub.log"

mkdir -p "$SPOKE_HOME" "$HUB_HOME" "$SPOKE_WS" "$HUB_WS" "$FRAMES_DIR" "$OUTPUT_DIR"

BUILD_GOFLAGS="${GOFLAGS:+$GOFLAGS }-buildvcs=false"
if [[ ! -x "$KATA_BIN" ]]; then
    GOFLAGS="$BUILD_GOFLAGS" go -C "$REPO_ROOT" build -o "$KATA_BIN" ./cmd/kata
fi
if [[ ! -x "$CAPTURE_BIN" ]]; then
    GOFLAGS="$BUILD_GOFLAGS" go -C "$REPO_ROOT" build -o "$CAPTURE_BIN" ./cmd/docs-tui-screenshots
fi

cat >"$HUB_HOME/config.toml" <<EOF
[auth]
token = "$DEMO_HUB_AUTH_VALUE"
trust_private_network = true
EOF

KATA_HOME="$HUB_HOME" \
KATA_DB="$HUB_HOME/kata.db" \
    "$KATA_BIN" daemon start --foreground --listen 127.0.0.1:0 >"$HUB_LOG" 2>&1 &
HUB_PID=$!
wait_for_log "$HUB_LOG" "kata daemon: listening on"
HUB_BOUND="$(sed -n 's/.*kata daemon: listening on //p' "$HUB_LOG" | tail -n 1)"
HUB_URL="http://${HUB_BOUND}"

KATA_HOME="$HUB_HOME" \
KATA_DB="$HUB_HOME/kata.db" \
KATA_SERVER="$HUB_URL" \
KATA_AUTH_TOKEN="$DEMO_HUB_AUTH_VALUE" \
KATA_ALLOW_INSECURE=1 \
    "$KATA_BIN" --workspace "$HUB_WS" init --project demo-hub-project >/dev/null

KATA_HOME="$SPOKE_HOME" \
KATA_DB="$SPOKE_HOME/kata.db" \
KATA_AUTHOR=demo-operator \
    "$KATA_BIN" --workspace "$SPOKE_WS" init --project demo-spoke-project >/dev/null

cat >"$SPOKE_HOME/config.toml" <<EOF
active_daemon = "demo-spoke"

[[daemon]]
name = "demo-spoke"
local = true

[[daemon]]
name = "demo-hub"
url = "$HUB_URL"
token_env = "KATA_DEMO_HUB_AUTH"
allow_insecure = true
EOF

parent_ref="$(create_demo_issue \
    "ship federation TUI enrollment" \
    --owner demo-operator \
    --label federation \
    --priority 1)"
child_ref="$(create_demo_issue \
    "show selected spoke project everywhere" \
    --parent "$parent_ref" \
    --owner demo-operator \
    --label tui \
    --priority 0)"
create_demo_issue \
    "separate hub auth from spoke auth" \
    --parent "$parent_ref" \
    --owner demo-reviewer \
    --label auth \
    --priority 1 >/dev/null
create_demo_issue \
    "capture docs screenshots with simulated data" \
    --parent "$parent_ref" \
    --owner demo-docs \
    --label docs \
    --priority 2 >/dev/null
create_demo_issue \
    "cover project-selector F shortcut" \
    --parent "$child_ref" \
    --owner demo-agent \
    --label tui >/dev/null
create_demo_issue \
    "prepare docs asset branch workflow" \
    --owner demo-docs \
    --label docs \
    --priority 2 >/dev/null
create_demo_issue \
    "review remote daemon catalog config" \
    --owner demo-reviewer \
    --label operations >/dev/null

KATA_HOME="$SPOKE_HOME" \
KATA_DB="$SPOKE_HOME/kata.db" \
KATA_AUTHOR=demo-operator \
    "$KATA_BIN" --workspace "$SPOKE_WS" edit "$parent_ref" \
    --priority 0 \
    --agent >/dev/null

env -u NO_COLOR -u CLICOLOR -u CLICOLOR_FORCE -u FORCE_COLOR \
    TZ=UTC \
    TERM=xterm-256color \
    COLORTERM=truecolor \
    KATA_HOME="$SPOKE_HOME" \
    KATA_DB="$SPOKE_HOME/kata.db" \
    KATA_AUTHOR=demo-operator \
    KATA_DEMO_HUB_AUTH="$DEMO_HUB_AUTH_VALUE" \
    KATA_COLOR_MODE=dark \
    "$CAPTURE_BIN" \
        --out "$FRAMES_DIR" \
        --workspace "$SPOKE_WS" \
        --project demo-spoke-project \
        --initial-issue "$parent_ref" \
        --hub-daemon demo-hub \
        --hub-authority "$HUB_BOUND" \
        --width "$WIDTH" \
        --height "$HEIGHT"

for name in \
    tui/hero \
    federation-tui/list \
    federation-tui/select-hub \
    federation-tui/select-hub-project \
    federation-tui/preview \
    federation-tui/result; do
    render_svg "$name"
done

echo "Generated federation TUI screenshots in $OUTPUT_DIR"
