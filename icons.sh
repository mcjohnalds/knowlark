#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

command -v inkscape >/dev/null || die "inkscape is not installed"
command -v sips >/dev/null || die "sips is not installed"

tmp=$(mktemp -d) || die "cannot make a temp directory"
trap 'rm -rf "$tmp"' EXIT

sed -e 's/currentColor/#fbfaf6/g' \
  -e 's/var(--accent-foreground)/#1d6b4f/g' \
  internal/site/lark.svg >"$tmp/lark.svg" || die "cannot recolor the lark"

cat >"$tmp/icon.svg" <<EOF || die "cannot write the icon"
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 120">
  <rect width="120" height="120" rx="30" fill="#1d6b4f" />
  <g transform="translate(9 11) scale(0.86)">
$(cat "$tmp/lark.svg")
  </g>
</svg>
EOF

cat >"$tmp/og-image.svg" <<EOF || die "cannot write the open graph image"
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1200 630">
  <rect width="1200" height="630" fill="#1d6b4f" />
  <svg x="411" y="126" width="378" height="378">
$(cat "$tmp/lark.svg")
  </svg>
</svg>
EOF

inkscape "$tmp/og-image.svg" -w 1200 -h 630 \
  -o internal/site/og-image.png >/dev/null ||
  die "cannot draw the open graph image"

inkscape "$tmp/icon.svg" -w 32 -h 32 -o "$tmp/icon-32.png" >/dev/null ||
  die "cannot draw the 32 pixel icon"

inkscape "$tmp/icon.svg" -w 180 -h 180 \
  -o internal/site/apple-touch-icon.png >/dev/null ||
  die "cannot draw the apple touch icon"

sips -s format ico "$tmp/icon-32.png" \
  --out internal/site/favicon.ico >/dev/null ||
  die "cannot pack the favicon"
