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

get_current_branch() {
  branch=$(git rev-parse --abbrev-ref HEAD) || return 1
  check_branch_name "$branch" || return 1
  printf '%s\n' "$branch"
}

terraform_state_bucket() {
  account=$(aws sts get-caller-identity --query Account --output text) ||
    return 1
  printf '%s\n' "knowlark-tfstate-$account-$AWS_REGION"
}

init_terraform() {
  state_bucket=$(terraform_state_bucket) || return 1
  terraform -chdir=terraform/app init -input=false \
    -backend-config="bucket=$state_bucket" \
    -backend-config="region=$AWS_REGION"
}

read_outputs() {
  TF_WORKSPACE=$(get_current_branch) || return 1
  export TF_WORKSPACE
  init_terraform >/dev/null || return 1
  terraform -chdir=terraform/app output -json
}

. ./config.sh || die "cannot read config.sh"
