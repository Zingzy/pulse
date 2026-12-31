# syntax=docker/dockerfile:1.7

FROM golang:1.24-bookworm AS builder

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    libx264-dev \
    libx11-dev \
    libxext-dev \
    libxdamage-dev \
    libxfixes-dev \
    libxrandr-dev \
    libxtst-dev \
    pkg-config \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src
COPY server/linux-gpu/go.mod ./server/linux-gpu/go.mod
COPY server/linux/go.mod server/linux/go.sum ./server/linux/

WORKDIR /src/server/linux
RUN go mod download

WORKDIR /src
COPY server/linux-gpu/ ./server/linux-gpu/
COPY server/linux/ ./server/linux/

WORKDIR /src/server/linux
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /usr/local/bin/pulse .

FROM debian:bookworm-slim AS runtime

ENV DEBIAN_FRONTEND=noninteractive \
    DISPLAY=:99 \
    PULSE_GEOMETRY=1280x720 \
    PULSE_PORT=8080 \
    PULSE_WT_PORT=8443

RUN apt-get update && apt-get install -y --no-install-recommends \
    libx264-164 \
    libopus0 \
    libx11-6 \
    libxext6 \
    libxdamage1 \
    libxfixes3 \
    libxrandr2 \
    libxtst6 \
    xsel \
    xvfb \
    openbox \
    xterm \
    x11-xserver-utils \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --shell /bin/bash pulse \
    && mkdir -p /tmp/.X11-unix \
    && chmod 1777 /tmp/.X11-unix

COPY --from=builder --chmod=0755 /usr/local/bin/pulse /usr/local/bin/pulse
COPY --chmod=0755 docker/entrypoint.sh /usr/local/bin/entrypoint.sh

EXPOSE 8080/tcp
EXPOSE 8443/udp

HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
    CMD bash -c 'exec 3<>/dev/tcp/127.0.0.1/${PULSE_PORT:-8080} && printf "GET /healthz HTTP/1.0\r\nHost: localhost\r\n\r\n" >&3 && grep -q "200 OK" <&3'

USER pulse
WORKDIR /home/pulse

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
