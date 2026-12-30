# Stage 1: Build Go app
FROM golang:1.26-alpine AS go-builder

RUN apk add --no-cache gcc musl-dev

WORKDIR /build
COPY go.mod go.sum* ./
RUN go mod download 2>/dev/null || true
COPY . .
RUN go install github.com/a-h/templ/cmd/templ@v0.3.1020 && templ generate
ARG REVISION=unknown
RUN CGO_ENABLED=0 go build -ldflags "-X main.revision=${REVISION}" -o bluforge .

# Stage 2: Runtime
FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive

ARG MAKEMKV_VERSION=1.18.3
ENV MAKEMKV_VERSION=${MAKEMKV_VERSION}

# Runtime dependencies + build tools required for MakeMKV compilation at first start.
# libcurl4t64: makemkvcon loads libcurl via dlopen() at runtime for SDF/LibreDrive
#              data downloads — it does NOT appear in ldd output.
# zlib1g:      compression library needed by libcurl and makemkvcon.
# lsscsi:      drive detection via SCSI bus scanning.
# build-essential, pkg-config, wget, *-dev: required to compile MakeMKV from source
#              at container startup (see entrypoint.sh).
# gddrescue provides ddrescue, which recovers what is still readable from a
# scratched disc. MakeMKV abandons a title on an unrecoverable read; ddrescue
# zero-fills it so the read succeeds and the film survives with a glitch.
#
# strace records the SCSI commands makemkvcon sends a drive when the
# "Record drive commands" setting is on. See internal/makemkv/trace.go.
#
# default-jre-headless is for BD-Java. Blu-rays can carry Java programs that
# hold track metadata, select playlists, and on some discs take part in the
# copy protection. Without a java binary MakeMKV warns on every such disc, gets
# track names wrong, cannot open discs using fake-playlist protection or
# Soft-KCD at all, and has been reported to save segments out of order.
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg ca-certificates gddrescue \
    default-jre-headless \
    libssl3 libexpat1 \
    libcurl4t64 zlib1g lsscsi \
    gosu libcap2-bin tini strace \
    build-essential pkg-config wget \
    libc6-dev libssl-dev libexpat1-dev zlib1g-dev \
    libavcodec-dev libavutil-dev libavformat-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY --from=go-builder /build/bluforge .
# The drive-isolation helper: the same binary, carrying the one capability
# it needs to give makemkvcon a private /dev. +ei grants CAP_SYS_ADMIN only
# when the caller holds it as inheritable, which the entrypoint arranges for
# BluForge alone; the server itself never has it in effect. See
# internal/makemkv/isolate.go.
RUN cp /app/bluforge /app/bluforge-isolate && setcap cap_sys_admin+ei /app/bluforge-isolate
COPY --from=go-builder /build/static ./static

COPY entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh

EXPOSE 9160

VOLUME ["/config", "/output"]

# tini runs as PID 1 and reaps orphans. makemkvcon and mount leave helper
# processes behind, and the kernel hands orphans to PID 1. Go reaps only its
# own children, so with BluForge as PID 1 each orphan became a zombie.
ENTRYPOINT ["/usr/bin/tini", "--", "/app/entrypoint.sh"]
