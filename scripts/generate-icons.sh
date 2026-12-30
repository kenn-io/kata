#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
mode=${1:-}
if [ "$#" -gt 1 ] || { [ -n "$mode" ] && [ "$mode" != --check ]; }; then
  echo "Usage: $0 [--check]" >&2
  exit 2
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/kata-icons.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT HUP INT TERM
svg="$root/docs/website/favicon.svg"
for size in 16 32 48 256; do
  rsvg-convert --width "$size" --height "$size" --output "$tmp/$size.png" "$svg"
done
rsvg-convert --width 180 --height 180 --background-color '#0a0a0a' --output "$tmp/apple-touch-icon.png" "$svg"
icotool --create --output "$tmp/favicon.ico" "$tmp/16.png" "$tmp/32.png" "$tmp/48.png"
magick "$tmp/256.png" -strip -define png:exclude-chunks=date,time "$tmp/icon.png"

for entry in 'favicon.ico:assets/icons/favicon.ico' 'apple-touch-icon.png:assets/icons/apple-touch-icon.png' 'icon.png:internal/mcpicon/assets/icon.png'; do
  source=${entry%%:*}
  dest=${entry#*:}
  if [ "$mode" = --check ]; then
    if ! cmp -s "$tmp/$source" "$root/$dest"; then
      echo "$dest differs; run scripts/generate-icons.sh with the documented tools" >&2
      exit 1
    fi
  else
    cp "$tmp/$source" "$root/$dest"
  fi
done
