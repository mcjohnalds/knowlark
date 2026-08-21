# Shared setup for the scripts in this repo. Usage:
#
#   . "$(dirname "$0")/lib.sh" || exit 1

prog=${0##*/}
prog=${prog%.sh}

die() {
  echo "$prog: $*" >&2
  exit 1
}

# Print Go version from go.mod.
read_go_version() {
  awk '$1 == "go" { print $2; exit }' go.mod | grep .
}

cd "$(dirname "$0")" || die "cannot find the repo"

. ./config.sh || die "cannot read config.sh"
