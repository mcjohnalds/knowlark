# Image used to build and deploy Cram.

FROM public.ecr.aws/amazonlinux/amazonlinux:2023

ARG GO_VERSION=1.26.5
ARG TERRAFORM_VERSION=1.15.8
ARG SHFMT_VERSION=3.13.1
ARG PRETTIER_VERSION=3.9.6

ENV CURL="curl -sSfL --retry 10 --retry-all-errors"
ENV FETCH="$CURL --continue-at -"

RUN dnf -y install ca-certificates tar gzip zip unzip git jq nodejs24 \
  nodejs24-npm awscli-2 findutils diffutils procps-ng && dnf clean all

RUN $CURL "https://go.dev/dl/go$GO_VERSION.linux-arm64.tar.gz" \
  | tar -C /usr/local -xz

RUN base=https://releases.hashicorp.com/terraform \
  && name=terraform_${TERRAFORM_VERSION}_linux_arm64.zip \
  && $FETCH -o /tmp/terraform.zip "$base/$TERRAFORM_VERSION/$name" \
  && unzip -qod /usr/local/bin /tmp/terraform.zip \
  && rm /tmp/terraform.zip

RUN base=https://github.com/mvdan/sh/releases/download \
  && $FETCH -o /usr/local/bin/shfmt \
  "$base/v$SHFMT_VERSION/shfmt_v${SHFMT_VERSION}_linux_arm64" \
  && chmod +x /usr/local/bin/shfmt

RUN npm install -g --no-fund --no-audit "prettier@$PRETTIER_VERSION"

ENV PATH=/usr/local/go/bin:$PATH
ENV GOCACHE=/go/build-cache
ENV GOMODCACHE=/go/pkg/mod
