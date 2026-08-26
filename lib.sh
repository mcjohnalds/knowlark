# Shared setup for the scripts in this repo. Change to the root of the repo,
# then use it:
#
#   cd "$(dirname "$0")" || exit 1
#   . ./lib.sh || exit 1

prog=${0##*/}
prog=${prog%.sh}

die() {
  echo "$prog: $*" >&2
  exit 1
}

check_branch_name() {
  printf '%s' "$1" | grep -qxE '[a-z0-9][a-z0-9-]{0,19}' ||
    die "the branch name must be 1-20 lowercase letters, digits, or dashes"
}

terraform_state_bucket() {
  account=$(aws sts get-caller-identity --query Account --output text) ||
    return 1
  printf '%s\n' "knowlark-tfstate-$account-$AWS_REGION"
}

. ./config.sh || die "cannot read config.sh"
