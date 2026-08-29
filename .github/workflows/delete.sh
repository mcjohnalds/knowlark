#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

[ $# -eq 1 ] || die "usage: delete.sh <branch>"

branch=$1
check_branch_name "$branch"
[ "$branch" != main ] || die "refusing to destroy the main workspace"

mkdir -p build || die "cannot create the build directory"
for name in api ops inbox; do
  [ -f "build/$name.zip" ] || : >"build/$name.zip" ||
    die "cannot create build/$name.zip"
done

init_terraform app || die "cannot initialize terraform/app"

workspaces=$(terraform -chdir=terraform/app workspace list | tr -d ' *') ||
  die "cannot list the workspaces"

if ! printf '%s\n' "$workspaces" | grep -qxF -- "$branch"; then
  echo "The $branch workspace does not exist."
  exit 0
fi

terraform -chdir=terraform/app workspace select "$branch" ||
  die "cannot select the $branch workspace"

echo "Destroying the $branch workspace."

terraform -chdir=terraform/app destroy -input=false -auto-approve ||
  die "cannot destroy $branch"

terraform -chdir=terraform/app workspace select main ||
  die "cannot select the main workspace"

terraform -chdir=terraform/app workspace delete "$branch" ||
  die "cannot delete the $branch workspace"
