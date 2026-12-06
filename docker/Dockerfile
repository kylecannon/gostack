# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# Every base image below is pinned by the digest of its multi-arch index, and
# the Python packages by docker/requirements.txt (exact versions and hashes), so
# one commit builds the same image. To move a pin, resolve the new digest with
# `docker buildx imagetools inspect <tag>` and regenerate the requirements with
# the pip-compile line at the top of docker/requirements.txt.
#
# The full image: gostack plus bash, curl, python3, awscli and awslocal, so
# boot.d/ready.d shell and python hooks run, as in LocalStack's own image.
# docker/Dockerfile.slim is the static-binary variant.
#
#   make image        builds this file as gostack:dev
#
# The toolchain pin comes from go.mod through the Makefile (GOTOOLCHAIN build
# arg); the default below is for a bare `docker build`.

# The build stage always runs on the builder's own architecture and
# cross-compiles, so a multi-arch build never emulates the Go compiler.
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build

ARG GOTOOLCHAIN=go1.27.4
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH

ENV GOTOOLCHAIN=${GOTOOLCHAIN} \
    CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH}

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/gostack ./cmd/gostack

# LICENSE, NOTICE and the licence text of every module in the binary's build
# info, read from the module cache.
RUN --mount=type=cache,target=/go/pkg/mod \
    bash scripts/collect-licenses.sh /out/gostack /out/licenses

# LocalStack's lambda-runtime-init, which Lambda copies into each function's
# container, at the release and checksum specs/SOURCES.lock pins, with its
# licence files.
RUN case "$TARGETARCH" in arm64) arch=arm64 ;; *) arch=x86_64 ;; esac && \
    repo=$(awk '$1 == "lambda_init_repo" { print $2 }' specs/SOURCES.lock) && \
    version=$(awk '$1 == "lambda_init_version" { print $2 }' specs/SOURCES.lock) && \
    sum=$(awk -v k="lambda_init_sha256_$arch" '$1 == k { print $2 }' specs/SOURCES.lock) && \
    mkdir -p /out/lambda-runtime-init /out/licenses/lambda-runtime-init && \
    curl -fsSL --retry 3 -o /out/lambda-runtime-init/init \
      "$repo/releases/download/$version/aws-lambda-rie-$arch" && \
    echo "$sum  /out/lambda-runtime-init/init" | sha256sum -c - && \
    chmod 0755 /out/lambda-runtime-init/init && \
    cp specs/lambda-runtime-init/* /out/licenses/lambda-runtime-init/

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

ENV PYTHONUNBUFFERED=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    PIP_NO_CACHE_DIR=1 \
    VIRTUAL_ENV=/opt/venv \
    PATH=/opt/venv/bin:$PATH

# awscli and awscli-local in a venv on PATH, as LocalStack's Dockerfile installs
# them (lines 91-93), without touching the system python.
COPY docker/requirements.txt /tmp/requirements.txt
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    rm -f /etc/apt/apt.conf.d/docker-clean && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
      bash ca-certificates curl python3 python3-venv && \
    python3 -m venv /opt/venv && \
    pip install --require-hashes -r /tmp/requirements.txt && \
    rm /tmp/requirements.txt

# The state directory and the marker files LocalStack's Dockerfile creates
# (lines 74 and 179). internal/config reads them to decide it runs in a
# container.
RUN mkdir -p /var/lib/localstack /usr/lib/localstack /tmp/localstack && \
    chmod -R 777 /var/lib/localstack /tmp/localstack && \
    touch /tmp/localstack/.marker /usr/lib/localstack/.community-version

COPY --from=build /out/gostack /usr/local/bin/gostack
COPY --from=build /out/licenses/ /usr/share/licenses/gostack/
COPY --from=build /out/lambda-runtime-init/init /usr/lib/gostack/lambda-runtime-init/init
RUN ln -s gostack /usr/local/bin/localstack
# LocalStack's entrypoint path, which Testcontainers for Java runs.
COPY --chmod=0755 docker/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

EXPOSE 4566 4510-4559

HEALTHCHECK --interval=10s --start-period=15s --retries=5 --timeout=10s \
    CMD ["localstack", "status", "services", "--format=json"]

VOLUME /var/lib/localstack

LABEL org.opencontainers.image.source="https://github.com/kylecannon/gostack" \
      org.opencontainers.image.description="gostack, a LocalStack-compatible AWS emulator"

# Root, matching LocalStack. As PID 1 gostack supervises itself.
ENTRYPOINT ["gostack"]
