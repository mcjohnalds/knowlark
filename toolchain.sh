#!/bin/sh
# Run ci.sh inside the toolchain image, building the image if ECR lacks it.
#
#   ./toolchain.sh

set -o pipefail

region=us-west-2

die() {
  echo "toolchain: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
registry=$account.dkr.ecr.$region.amazonaws.com

tag=$(sha256sum Dockerfile | cut -c1-16) || die "cannot hash the Dockerfile"
image=$registry/cram-toolchain:$tag

aws ecr get-login-password | docker login --username AWS \
  --password-stdin "$registry" >/dev/null || die "cannot log in to ECR"

if docker pull "$image" >/dev/null 2>&1; then
  echo "toolchain: pulled $image."
else
  echo "toolchain: building $image."
  docker build -t "$image" . || die "cannot build the image"
  docker push "$image" >/dev/null || die "cannot push the image"
fi

docker run --rm --network host --workdir /src --volume "$PWD:/src" \
  --env AWS_CONTAINER_CREDENTIALS_RELATIVE_URI --env AWS_REGION \
  "$image" ./ci.sh || die "ci failed"
