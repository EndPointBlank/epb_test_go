# syntax=docker/dockerfile:1
#
# Multi-stage build for epb_test_go: a static binary on a distroless base.
#
# Multi-arch: staging runs this on a Graviton (linux/arm64) t4g.small, and an
# amd64 image pushes to ECR happily and then dies with an exec-format error at
# `docker compose up`. The build stage runs on the builder's own platform and
# cross-compiles (pure Go, CGO off), so an arm64 image does not need emulation.
#   docker build --platform linux/arm64 -t epb_test_go .
#
# There is no build argument for the version. (Of the siblings only epb_test_ex's
# image has one, GIT_SHA, as a fallback for when `git rev-parse HEAD` cannot
# run.) The commit is read at run time from GIT_COMMIT, which staging's compose
# sets from the run id for rails, java, js and ex; the binary is built with
# -buildvcs=false, so with GIT_COMMIT unset it reports "0".
ARG GO_IMAGE=golang:1.25
ARG RUNNER_IMAGE=gcr.io/distroless/static-debian12:nonroot

# ---------------------------------------------------------------------------
# Build stage
# ---------------------------------------------------------------------------
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build

ARG TARGETOS
ARG TARGETARCH
# The toolchain in the image is the toolchain used: never download another.
ENV CGO_ENABLED=0 GOTOOLCHAIN=local

WORKDIR /src

# The dependency layer is cached on go.mod and go.sum alone, so source edits do
# not re-download the SDK.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/epb_test_go .

# ---------------------------------------------------------------------------
# Runtime stage
# ---------------------------------------------------------------------------
# distroless/static carries CA certificates, which the TLS connection to the
# staging database and to intake needs, and nothing else.
FROM ${RUNNER_IMAGE}

COPY --from=build /out/epb_test_go /epb_test_go

# Matches the default in internal/app/config.go; overridable at runtime the
# same way as in the siblings.
ENV PORT=3005
EXPOSE 3005

ENTRYPOINT ["/epb_test_go"]
