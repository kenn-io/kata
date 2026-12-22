#!/usr/bin/env bash
# Print the Go packages that golangci-lint has to analyze for a change.
#
# `make lint` reports only issues on lines changed since the base commit, so
# analyzing any other package cannot add a result. A change to the linter or to
# the module graph selects every package.
#
# Usage: scripts/lint-packages.sh <base-commit>
set -euo pipefail

base="$1"
changed() {
    git diff --name-only --diff-filter=d "$base" -- "$@"
    git ls-files --others --exclude-standard -- "$@"
}

if [[ -n "$(changed go.mod go.sum .golangci.yml .custom-gcl.yml Makefile scripts/lint-packages.sh)" ]]; then
    echo ./...
    exit 0
fi

# go list prints nothing for a directory without files for this GOOS.
while IFS= read -r file; do
    case "/$file" in
        */testdata/* | */node_modules/*) ;;
        *) printf './%s\n' "$(dirname "$file")" ;;
    esac
done < <(changed '*.go') | sort -u | while IFS= read -r dir; do
    go list -e -f "{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}$dir{{end}}" "$dir"
done
