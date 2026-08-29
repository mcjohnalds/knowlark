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
  terraform -chdir="terraform/$1" init -input=false \
    -backend-config="bucket=$state_bucket" \
    -backend-config="region=$AWS_REGION"
}

put_state_bucket() {
  if ! aws s3api head-bucket --bucket "$1" >/dev/null 2>&1; then
    echo "Creating s3://$1 for the Terraform state."
    aws s3api create-bucket --bucket "$1" \
      --create-bucket-configuration "LocationConstraint=$AWS_REGION" \
      >/dev/null || return 1
  fi

  aws s3api put-bucket-versioning --bucket "$1" \
    --versioning-configuration Status=Enabled || return 1

  public_access=$(
    cat <<'JSON'
{
  "BlockPublicAcls": true,
  "IgnorePublicAcls": true,
  "BlockPublicPolicy": true,
  "RestrictPublicBuckets": true
}
JSON
  )

  aws s3api put-public-access-block --bucket "$1" \
    --public-access-block-configuration "$public_access" || return 1

  lifecycle=$(
    cat <<'JSON'
{
  "Rules": [
    {
      "ID": "expire-old-state-versions",
      "Status": "Enabled",
      "Filter": {},
      "NoncurrentVersionExpiration": {
        "NoncurrentDays": 30,
        "NewerNoncurrentVersions": 10
      },
      "AbortIncompleteMultipartUpload": {
        "DaysAfterInitiation": 7
      }
    }
  ]
}
JSON
  )

  aws s3api put-bucket-lifecycle-configuration --bucket "$1" \
    --lifecycle-configuration "$lifecycle" || return 1
}

apply_terraform() {
  root=$1
  shift
  echo "Applying terraform/$root."
  terraform -chdir="terraform/$root" apply -input=false -auto-approve "$@"
}

read_outputs() {
  TF_WORKSPACE=$(get_current_branch) || return 1
  export TF_WORKSPACE
  init_terraform app >/dev/null || return 1
  terraform -chdir=terraform/app output -json
}

. ./config.sh || die "cannot read config.sh"
