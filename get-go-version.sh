#!/bin/sh
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

awk '$1 == "go" { print $2; exit }' go.mod | grep .
