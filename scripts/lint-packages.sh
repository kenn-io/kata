#!/usr/bin/env bash
# Print the Go packages that golangci-lint has to analyze for a change.
#
# `make lint` reports only issues on lines changed since the base commit, so
# analyzing any other package cannot add a result. A change to the linter or to
# the module graph selects every package.
#
# LINT_GOOS=linux,windows selects for a run that lints for several systems. One
# list has to fit them all, so if they need different packages, it is every one.
#
# Usage: scripts/lint-packages.sh <base-commit>
set -euo pipefail

base=$(git rev-parse --verify --quiet "$1^{commit}") || {
    echo "lint-packages: base commit not found: '$1'" >&2
    exit 1
}
tracked=$(git diff --name-only --no-renames "$base")
untracked=$(git ls-files --others --exclude-standard)

dirs=()
while IFS= read -r file; do
    case "/$file" in
        /go.mod | /go.sum | /Makefile | /mise.toml | /.golangci.yml | /.golangci.size.yml | /.custom-gcl.yml | /scripts/lint-packages.sh)
            echo ./...
            exit 0
            ;;
        */testdata/* | */node_modules/*) ;;
        *.go) dirs+=("./$(dirname "$file")") ;;
    esac
done <<<"$tracked"$'\n'"$untracked"
if ((${#dirs[@]} == 0)); then exit 0; fi

# go list prints nothing for a deleted directory, or one without files for this GOOS.
sorted=$(printf '%s\n' "${dirs[@]}" | sort -u)
list() {
    while IFS= read -r dir; do
        go list -e -f "{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}$dir{{end}}" "$dir"
    done <<<"$sorted"
}
if [ -z "${LINT_GOOS:-}" ]; then
    list
    exit 0
fi
IFS=, read -ra systems <<<"$LINT_GOOS"
packages=$(GOOS=${systems[0]} list)
for goos in "${systems[@]:1}"; do
    if [ "$(GOOS=$goos list)" != "$packages" ]; then
        echo ./...
        exit 0
    fi
done
if [ -n "$packages" ]; then echo "$packages"; fi
