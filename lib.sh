# Shared setup for the scripts in this repo. Change to the root of the repo,
# then use it:
#
#   cd "$(dirname "$0")" || exit 1
#   . ./lib.sh || exit 1

export AWS_REGION=us-west-2

die() {
  echo "${0##*/}: $*" >&2
  exit 1
}

check_branch_name() {
  printf '%s' "$1" | grep -qxE '[a-z0-9][a-z0-9-]{0,19}' ||
    die "the branch name must be 1-20 lowercase letters, digits, or dashes"

  case "$1" in
    default | public | sys)
      die "the branch name must not be $1"
      ;;
  esac
}
