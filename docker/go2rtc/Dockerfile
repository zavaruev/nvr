# syntax=docker/dockerfile:labs
# Patched build for zavaruev/nvr: built from AlexxIT/go2rtc v1.10.0 with
# docker/go2rtc/racefix.patch applied (see racefix.patch). Stages mirror
# upstream docker/Dockerfile at the pinned tag; only additions are the
# version/revision -X ldflags stamps (G2R_* args) and OCI labels.

# 0. Prepare images
ARG PYTHON_VERSION="3.13"
ARG GO_VERSION="1.27"


# 1. Build go2rtc binary
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETPLATFORM
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG G2R_VERSION="1.10.0-patched.3"
ARG G2R_REVISION=""

ENV GOOS=${TARGETOS}
ENV GOARCH=${TARGETARCH}

WORKDIR /build

RUN apk add git

# Cache dependencies
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/.cache/go-build go mod download

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOARM="${TARGETVARIANT#v}" CGO_ENABLED=0 go build -ldflags "-s -w -X github.com/AlexxIT/go2rtc/internal/app.Version=${G2R_VERSION} -X github.com/AlexxIT/go2rtc/internal/app.Revision=${G2R_REVISION}" -trimpath


# 2. Final image
FROM python:${PYTHON_VERSION}-alpine AS base

# Install ffmpeg, tini (for signal handling),
# and other common tools for the echo source.
# alsa-plugins-pulse for ALSA support (+0MB)
# font-droid for FFmpeg drawtext filter (+2MB)
RUN apk add --no-cache tini ffmpeg ffplay bash curl jq alsa-plugins-pulse font-droid

# Hardware Acceleration for Intel CPU (+50MB)
ARG TARGETARCH

RUN if [ "${TARGETARCH}" = "amd64" ]; then apk add --no-cache libva-intel-driver intel-media-driver; fi

# Hardware: AMD and NVidia VAAPI (not sure about this)
# RUN libva-glx mesa-va-gallium
# Hardware: AMD and NVidia VDPAU (not sure about this)
# RUN libva-vdpau-driver mesa-vdpau-gallium (+150MB total)

COPY --from=build /build/go2rtc /usr/local/bin/

ARG G2R_VERSION="1.10.0-patched.3"
ARG G2R_REVISION=""
LABEL org.opencontainers.image.title="go2rtc (patched)" \
      org.opencontainers.image.description="go2rtc 1.10.0 with concurrent-map race fixes (AlexxIT/go2rtc#2443)" \
      org.opencontainers.image.source="https://github.com/zavaruev/nvr" \
      org.opencontainers.image.version="${G2R_VERSION}" \
      org.opencontainers.image.revision="${G2R_REVISION}"

EXPOSE 1984 8554 8555 8555/udp
ENTRYPOINT ["/sbin/tini", "--"]
VOLUME /config
WORKDIR /config

CMD ["go2rtc", "-config", "/config/go2rtc.yaml"]
