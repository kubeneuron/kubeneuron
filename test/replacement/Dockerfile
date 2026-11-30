# syntax=docker/dockerfile:1
# SPDX-License-Identifier: Apache-2.0
# The rehearsal controller of one scenario: the rehearsal-controller target,
# with the scenario's settings from the build args in its environment.
# REHEARSAL_CONTROLLER_IMAGE names a local image of that target built before,
# as CI builds it once per run; by default this file builds the target.
ARG REHEARSAL_CONTROLLER_IMAGE=rehearsal-controller
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
      -overlay=test/replacement/overlay.json -trimpath -ldflags="-s -w" \
      -o /out/controller ./cmd/kubeneuron-controller

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS rehearsal-controller
COPY --from=build /out/controller /kubeneuron-controller
ENTRYPOINT ["/kubeneuron-controller"]

FROM ${REHEARSAL_CONTROLLER_IMAGE}
ARG REHEARSAL_FIRST_NODE
ARG REHEARSAL_DELETE_SNAPSHOT
ARG REHEARSAL_REUSE_MACHINE
ARG REHEARSAL_LOSE
ARG REHEARSAL_AWS_LEAVE
ARG REHEARSAL_AWS_LAUNCH
ARG REHEARSAL_AKS_GATE
ARG REHEARSAL_AKS_GROW
ARG REHEARSAL_AKS_DELETE
ARG REHEARSAL_REMOVE_FIRST_DEADLINE
ARG REHEARSAL_GKE_REFUSE
ENV REHEARSAL_DELETE_SNAPSHOT=$REHEARSAL_DELETE_SNAPSHOT REHEARSAL_REUSE_MACHINE=$REHEARSAL_REUSE_MACHINE REHEARSAL_LOSE=$REHEARSAL_LOSE
ENV REHEARSAL_AWS_LEAVE=$REHEARSAL_AWS_LEAVE REHEARSAL_AWS_LAUNCH=$REHEARSAL_AWS_LAUNCH
ENV REHEARSAL_FIRST_NODE=$REHEARSAL_FIRST_NODE
ENV REHEARSAL_AKS_GATE=$REHEARSAL_AKS_GATE REHEARSAL_AKS_GROW=$REHEARSAL_AKS_GROW REHEARSAL_AKS_DELETE=$REHEARSAL_AKS_DELETE
ENV REHEARSAL_REMOVE_FIRST_DEADLINE=$REHEARSAL_REMOVE_FIRST_DEADLINE
ENV REHEARSAL_GKE_REFUSE=$REHEARSAL_GKE_REFUSE
