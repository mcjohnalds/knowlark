#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

destroy_workspace() {
  root=$1
  branch=$2

  terraform -chdir="terraform/$root" init -input=false \
    -backend-config="bucket=$state_bucket" || return 1

  workspaces=$(terraform -chdir="terraform/$root" workspace list |
    tr -d ' *') || return 1

  if ! printf '%s\n' "$workspaces" | grep -qxF -- "$branch"; then
    echo "The $branch workspace does not exist in terraform/$root."
    return 0
  fi

  terraform -chdir="terraform/$root" workspace select "$branch" || return 1

  echo "Destroying the $branch workspace in terraform/$root."

  terraform -chdir="terraform/$root" destroy -input=false -auto-approve ||
    return 1

  terraform -chdir="terraform/$root" workspace select main || return 1

  terraform -chdir="terraform/$root" workspace delete "$branch"
}

[ $# -eq 1 ] || die "usage: delete.sh <branch>"

branch=$1
check_branch_name "$branch"
[ "$branch" != main ] || die "refusing to destroy the main workspace"

export TF_VAR_domain="$branch.sandbox.knowlark.com"

mkdir -p build || die "cannot create the build directory"
for name in api ops; do
  [ -f "build/$name.zip" ] || : >"build/$name.zip" ||
    die "cannot create build/$name.zip"
done

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

destroy_workspace app "$branch" || die "cannot destroy $branch in app"

destroy_workspace database "$branch" ||
  die "cannot destroy $branch in database"
